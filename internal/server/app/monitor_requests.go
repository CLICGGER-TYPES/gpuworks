package app

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/monitorapi"
	"gpuworks.ai/gpuworks/internal/server/obsfan"
	"gpuworks.ai/gpuworks/internal/server/opsstats"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
	"gpuworks.ai/gpuworks/internal/server/uxstore"
)

// requestSource is monitorapi.RequestSource over the gateway's in-flight
// table and the request records (ux.db) of every control-plane member
// (obsfan, ADR 0120 decision 4.2).
type requestSource struct {
	store *store.Store
	live  func(deploymentID uint, limit int) uxrecord.LiveSnapshot
	fan   *obsfan.Reader
	now   func() time.Time

	mu       sync.Mutex
	names    map[uint]string
	namesAt  time.Time
	namesTTL time.Duration
}

// keyNamesTTL bounds how stale a renamed key's name may show in the request
// view, which a browser polls every few seconds.
const keyNamesTTL = 10 * time.Second

func newRequestSource(st *store.Store, live func(uint, int) uxrecord.LiveSnapshot, fan *obsfan.Reader) *requestSource {
	return &requestSource{store: st, live: live, fan: fan, now: time.Now, namesTTL: keyNamesTTL}
}

func (s *requestSource) DeploymentExists(id uint) bool {
	_, err := s.store.GetDeployment(id)
	return err == nil
}

func (s *requestSource) Live(deploymentID uint, limit int) uxrecord.LiveSnapshot {
	return s.live(deploymentID, limit)
}

func (s *requestSource) History(ctx context.Context, q monitorapi.HistoryQuery) ([]uxrecord.Request, string, dto.Coverage, error) {
	page, err := s.fan.RequestPage(ctx, uxstore.RequestQuery{
		DeploymentID: q.DeploymentID, FromMS: q.FromMS, ToMS: q.ToMS,
		APIKeyID: q.APIKeyID, InstanceUUID: q.InstanceUUID, PriorityClass: q.PriorityClass, Results: q.Results,
		MinEndMS: q.MinEndMS, MaxEndMS: q.MaxEndMS, MinTTFTMS: q.MinTTFTMS, MaxTTFTMS: q.MaxTTFTMS, Limit: q.Limit,
	}, q.Cursor)
	if errors.Is(err, uxstore.ErrBadQuery) {
		return nil, "", dto.Coverage{}, fmt.Errorf("%w: %w", monitorapi.ErrBadHistoryQuery, err)
	}
	if err != nil {
		return nil, "", dto.Coverage{}, err
	}
	records := make([]uxrecord.Request, 0, len(page.Requests))
	for _, r := range page.Requests {
		records = append(records, r.Request)
	}
	return records, page.Cursor, coverageDTO(page.Coverage), nil
}

func (s *requestSource) Grid(ctx context.Context, deploymentID uint, kind string, fromMS, toMS int64) ([]uxrecord.Cell, dto.Coverage, error) {
	res, err := s.fan.RequestGrid(ctx, uxstore.GridQuery{DeploymentID: deploymentID, Kind: kind, FromMS: fromMS, ToMS: toMS})
	return res.Cells, coverageDTO(res.Coverage), err
}

func (s *requestSource) Counts(ctx context.Context, deploymentID uint, fromMS, toMS int64) (monitorapi.RequestCounts, dto.Coverage, error) {
	res, err := s.fan.RequestCoverage(ctx, deploymentID, fromMS, toMS)
	c := res.Stats
	return monitorapi.RequestCounts{Total: c.Total, WithUsage: c.WithUsage, WithCache: c.WithCache}, coverageDTO(res.Coverage), err
}

func (s *requestSource) Latency(ctx context.Context, deploymentID uint, fromMS, toMS int64) (uxrecord.LatencySums, dto.Coverage, error) {
	res, err := s.fan.RequestLatency(ctx, deploymentID, fromMS, toMS)
	return res.Sums, coverageDTO(res.Coverage), err
}

// Lookup finds the tenant's requests on every member: the tenant's
// requests are those of its deployments and keys, which each member reads
// from its handle (ADR 0099 decision 5).
func (s *requestSource) Lookup(ctx context.Context, q monitorapi.LookupQuery) ([]uxrecord.Request, dto.Coverage, error) {
	res, err := s.fan.LookupRequests(ctx, q.Tenant, uxstore.LookupQuery{TraceID: q.TraceID, RequestID: q.RequestID, FromMS: q.FromMS, ToMS: q.ToMS, Limit: q.Limit})
	if errors.Is(err, uxstore.ErrBadQuery) {
		return nil, dto.Coverage{}, fmt.Errorf("%w: %w", monitorapi.ErrBadHistoryQuery, err)
	}
	if err != nil {
		return nil, dto.Coverage{}, err
	}
	records := make([]uxrecord.Request, 0, len(res.Requests))
	for _, r := range res.Requests {
		records = append(records, r.Request)
	}
	return records, coverageDTO(res.Coverage), nil
}

// DeploymentNames names the deployments of a lookup's requests (a handful)
// by their served name, in one read: a deleted one by the name it left. A
// failed read names none, as for deployments deleted before names were
// kept.
func (s *requestSource) DeploymentNames(ids []uint) map[uint]monitorapi.DeploymentName {
	out := make(map[uint]monitorapi.DeploymentName, len(ids))
	names, err := s.store.DeploymentNames(ids)
	if err != nil {
		return out
	}
	for id, n := range names {
		name := n.ServedName
		if name == "" {
			name = n.Name
		}
		out[id] = monitorapi.DeploymentName{Name: name, Deleted: n.Deleted}
	}
	return out
}

// KeyNames names API keys by id, from a list refreshed at most every
// namesTTL. A failed refresh keeps the previous names.
func (s *requestSource) KeyNames() map[uint]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.names != nil && s.now().Sub(s.namesAt) < s.namesTTL {
		return s.names
	}
	keys, err := s.store.ListAPIKeysAcrossTenants()
	if err != nil {
		if s.names == nil {
			return map[uint]string{}
		}
		return s.names
	}
	names := make(map[uint]string, len(keys))
	for _, key := range keys {
		names[key.ID] = key.Name
	}
	s.names, s.namesAt = names, s.now()
	return names
}

// flushRequestSinks makes a stopped Run's last requests visible while keeping
// the databases and fixed adapters available for another Run.
func (a *App) flushRequestSinks() {
	if a.ops != nil {
		a.ops.FinalFlush()
	}
	if a.obs != nil && a.obs.UX() != nil {
		if err := a.obs.UX().Sync(); err != nil {
			a.log.Warn("request store flush failed", "err", err)
		}
	}
}

// openRequestSinks registers ownership as each long-lived sink is opened, so
// New's deferred Close also handles partial construction failures.
func (a *App) openRequestSinks(readPrivateHosts func() []string) error {
	var err error
	if a.telemetry, err = newTelemetryWithPrivateHosts(a.replicated, a.store, readPrivateHosts); err != nil {
		return err
	}
	a.proxy.SetTraceSampler(a.telemetry.exporter.Sample)
	a.ops, err = opsstats.New(opsstats.Config{
		Settings:         a.replicated,
		DataDir:          a.cfg.DataDir,
		MetricsRetention: a.cfg.MetricsRetention,
		Since:            a.cfg.statisticsSince(),
		Member:           a.store.OpsStatsRepo(),
		Term:             a.termStore.OpsStatsRepo(),
		Tokens:           a.store.OpsStatsRepo(),
		Obs:              a.obs,
		TermFinalWrite:   func() time.Duration { return termFinalWriteFor(cluster.ProcessStorageTier()) },
		Log:              a.log,
	})
	if err != nil {
		return err
	}
	a.sched = newSchedulingActivity(a.store, a.termStore, a.ops)
	a.ops.SetScheduling(a.sched)
	// Each member readies its own files (ADR 0136, 后果); the architecture
	// check exempts this one ux.db argument from
	// member_local_reads_outside_fanout (scripts/arch-constraints.md).
	ctx := context.Background()
	replicaUX, err := replicaUXDataFiles(a.obs.replicas)
	if err != nil {
		return err
	}
	raise, err := readyDataFiles(ctx, a.store, a.log, dataFile{"ux.db", a.obs.UX()}, dataFile{"stats.db", a.ops.Stats()}, replicaUX)
	if err != nil {
		return err
	}
	a.dataFileTenancy = raise
	a.proxy.SetRequestSink(requestSink(a.obs.UX().Observe, a.ops.ObserveRequest, a.telemetry.exporter))
	return nil
}
