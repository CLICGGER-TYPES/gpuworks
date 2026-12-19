//go:build linux && dqlite

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"sync/atomic"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// memberAskStorageHeadroom is the member-route question name peers answer with
// their sampled StorageHeadroom (/_member/ask/storage_headroom, ADR 0109
// decisions 5 and 7).
const memberAskStorageHeadroom = "storage_headroom"

// memberStorageHeadroom owns the process-scoped headroom coordinator for a
// control-plane cluster member, shared across business generations like the
// clock and route verdicts.
type memberStorageHeadroom struct {
	dataDir  string
	dbPath   string
	coord    atomic.Pointer[cluster.HeadroomCoordinator]
	onSample atomic.Pointer[func(context.Context, cluster.StorageHeadroom)]
}

func (m *memberStorageHeadroom) setSampleObserver(fn func(context.Context, cluster.StorageHeadroom)) {
	if m == nil {
		return
	}
	if fn == nil {
		m.onSample.Store(nil)
		if c := m.coord.Load(); c != nil {
			c.SetSampleObserver(nil)
		}
		return
	}
	m.onSample.Store(&fn)
	if c := m.coord.Load(); c != nil {
		c.SetSampleObserver(fn)
		if cur := c.Headroom(); cur.Valid() {
			fn(context.Background(), cur)
		}
	}
}

func newMemberStorageHeadroom(dataDir, dbPath string) *memberStorageHeadroom {
	return &memberStorageHeadroom{dataDir: dataDir, dbPath: dbPath}
}

func (m *memberStorageHeadroom) raftDir() string {
	if m == nil || m.dataDir == "" {
		return ""
	}
	dbPath := m.dbPath
	if dbPath == "" {
		dbPath = filepath.Join(m.dataDir, "gpuworks.db")
	}
	return dbPath + ".dqlite"
}

func (m *memberStorageHeadroom) current() cluster.StorageHeadroom {
	if m == nil {
		return cluster.StorageHeadroom{}
	}
	if c := m.coord.Load(); c != nil {
		return c.Headroom()
	}
	return cluster.StorageHeadroom{}
}

func (m *memberStorageHeadroom) storageFull() bool {
	if m == nil {
		return false
	}
	if c := m.coord.Load(); c != nil {
		return c.StorageFull()
	}
	return false
}

func (m *memberStorageHeadroom) allHeadrooms() []cluster.MemberHeadroomSnapshot {
	if m == nil {
		return nil
	}
	if c := m.coord.Load(); c != nil {
		return c.AllHeadrooms()
	}
	return nil
}

func (m *memberStorageHeadroom) setForTest(memberID uint64, h cluster.StorageHeadroom, storageFull bool) {
	if m == nil {
		return
	}
	c := m.coord.Load()
	if c == nil {
		c = cluster.NewHeadroomCoordinator(cluster.HeadroomCoordinatorConfig{
			DataDir:           m.dataDir,
			RaftDir:           m.raftDir(),
			Node:              cluster.HandoverNode{Self: memberID},
			IsolatedHandovers: true,
		})
		if obs := m.onSample.Load(); obs != nil {
			c.SetSampleObserver(*obs)
		}
		m.coord.Store(c)
	}
	c.SetHeadroomForTest(h, storageFull)
}

func (m *memberStorageHeadroom) setPeerForTest(memberID uint64, h cluster.StorageHeadroom) {
	if m == nil {
		return
	}
	c := m.coord.Load()
	if c == nil {
		c = cluster.NewHeadroomCoordinator(cluster.HeadroomCoordinatorConfig{
			DataDir:           m.dataDir,
			RaftDir:           m.raftDir(),
			IsolatedHandovers: true,
		})
		m.coord.Store(c)
	}
	c.SetPeerHeadroomForTest(memberID, h)
}

func (m *memberStorageHeadroom) healthAnswer(memberID uint64) *dto.MemberStorageHeadroom {
	if m == nil {
		return nil
	}
	h := m.current()
	if !h.Valid() {
		return nil
	}
	check := cluster.EvaluateHeadroomCheck(memberID, h)
	return &dto.MemberStorageHeadroom{
		Level:          string(h.Level),
		AvailableBytes: h.AvailableBytes,
		TotalBytes:     h.TotalBytes,
		RequiredBytes:  h.RequiredBytes,
		CriticalBytes:  h.CriticalBytes,
		SampledAt:      h.SampledAt,
		Check: &dto.DiagnosticCheck{
			ID:     check.ID,
			Status: check.Status,
			Message: dto.ProductMessage{
				Code:    check.Code,
				Params:  check.Params,
				Message: check.Message,
			},
		},
	}
}

func (m *memberStorageHeadroom) enrollmentAnswer() *enrollment.ClusterStorageHeadroom {
	if m == nil {
		return nil
	}
	h := m.current()
	if !h.Valid() {
		return nil
	}
	return &enrollment.ClusterStorageHeadroom{
		Level:          string(h.Level),
		AvailableBytes: h.AvailableBytes,
		TotalBytes:     h.TotalBytes,
		RequiredBytes:  h.RequiredBytes,
		CriticalBytes:  h.CriticalBytes,
		SampledAt:      h.SampledAt,
	}
}

// startStorageHeadroom runs this member's periodic storage headroom sampler,
// leader banner poll, and proactive critical-storage handover loop until ctx
// ends or the returned stop function is called.
func (r *memberRuntime) startStorageHeadroom(ctx context.Context, a *App) (stop func()) {
	if r == nil || a == nil || a.store == nil || r.headroom == nil {
		return func() {}
	}
	node, ok := a.store.DatabaseHandoverNode()
	if !ok {
		return func() {}
	}
	st := a.store
	route := r.route
	isLeader := func() bool {
		if route != nil {
			if f := route.current.Load(); f != nil {
				if leader, known := f.observedLeader(); known {
					return leader == f.memberID()
				}
			}
		}
		return st.DatabaseLocalLeadership().Leading
	}
	maintenanceServing := func(qCtx context.Context) (bool, error) {
		phase, err := st.ReadMaintenancePhase(qCtx)
		if err != nil {
			return false, err
		}
		return phase.Phase == store.MaintenanceServing, nil
	}
	logFn := func() *slog.Logger {
		if a.log != nil {
			return a.log
		}
		return slog.Default()
	}
	var askPeer func(context.Context, uint64) (cluster.StorageHeadroom, error)
	if route != nil {
		askPeer = route.askStorageHeadroom
	}
	coord := cluster.NewHeadroomCoordinator(cluster.HeadroomCoordinatorConfig{
		DataDir:            r.headroom.dataDir,
		RaftDir:            r.headroom.raftDir(),
		Node:               node,
		StatFS:             diagnostics.FilesystemUsage,
		AskPeer:            askPeer,
		IsLeader:           isLeader,
		MaintenanceServing: maintenanceServing,
		Log:                logFn,
	})
	if obs := r.headroom.onSample.Load(); obs != nil {
		coord.SetSampleObserver(*obs)
	}
	r.headroom.coord.Store(coord)
	return coord.Start(ctx)
}

func (r *memberRuntime) storageHeadroomAnswer(a *App) *dto.MemberStorageHeadroom {
	if r == nil || r.headroom == nil {
		return nil
	}
	var memberID uint64
	if r.forward != nil {
		memberID = r.forward.memberID()
	}
	if memberID == 0 && a != nil && a.store != nil {
		if route, ok := a.store.ClusterSessionRoute(); ok {
			memberID = route.ID
		}
	}
	return r.headroom.healthAnswer(memberID)
}

// ownStorageHeadroomAnswerer serves POST /_member/ask/storage_headroom on the
// member route (ADR 0109 decisions 5 and 7).
func (a *App) ownStorageHeadroomAnswerer(name string) MemberAnswerer {
	if name != memberAskStorageHeadroom || a == nil {
		return nil
	}
	runtime, ok := a.ha.(*memberRuntime)
	if !ok || runtime.headroom == nil {
		return nil
	}
	return func(context.Context, []byte) ([]byte, error) {
		h := runtime.headroom.current()
		if !h.Valid() && runtime.headroom.dataDir != "" {
			if sampled, err := cluster.SampleStorageHeadroom(runtime.headroom.dataDir, runtime.headroom.raftDir(), diagnostics.FilesystemUsage, nil); err == nil {
				h = sampled
			}
		}
		return json.Marshal(h)
	}
}

func (f *memberForward) askStorageHeadroom(ctx context.Context, member uint64) (cluster.StorageHeadroom, error) {
	raw, err := f.ask(ctx, member, memberAskStorageHeadroom, nil)
	if err != nil {
		if errors.Is(err, ErrMemberAskNotFound) {
			return cluster.StorageHeadroom{}, cluster.ErrHeadroomQuestionUnknown
		}
		return cluster.StorageHeadroom{}, err
	}
	var h cluster.StorageHeadroom
	if err := json.Unmarshal(raw, &h); err != nil || !h.Valid() {
		return cluster.StorageHeadroom{}, fmt.Errorf("member %d gave no readable storage headroom answer", member)
	}
	return h, nil
}

func (m *memberRoute) askStorageHeadroom(ctx context.Context, member uint64) (cluster.StorageHeadroom, error) {
	if m == nil {
		return cluster.StorageHeadroom{}, ErrMemberRouteNotReady
	}
	forward := m.current.Load()
	if forward == nil {
		return cluster.StorageHeadroom{}, ErrMemberRouteNotReady
	}
	return forward.askStorageHeadroom(ctx, member)
}

// withStorageFull wraps next so business_write requests receive 507
// SERVER_STORAGE_FULL after admission checks (proof grace, business readiness,
// and drain accounting) have passed on either the direct or forwarded path.
func (f *memberForward) withStorageFull(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.refuseStorageFull(w, r) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *App) headroomObservation() func() *enrollment.ClusterStorageHeadroom {
	if a == nil {
		return nil
	}
	rt, ok := a.ha.(*memberRuntime)
	if !ok || rt.headroom == nil {
		return nil
	}
	return rt.headroom.enrollmentAnswer
}

// refuseStorageFull implements ADR 0109 decision 3 & 7 on the leader: when
// this leader's data directory headroom is critical and no ok voter can take
// over, business_write requests receive 507 SERVER_STORAGE_FULL while
// inference, auth, agent_enroll, agent connect, probes, and reads continue.
func (f *memberForward) refuseStorageFull(w http.ResponseWriter, r *http.Request) bool {
	if f == nil || f.headroom == nil || !f.headroom.storageFull() {
		return false
	}
	class := cluster.ClassifyPath(r.Method, r.URL.Path, r.URL.Query().Get("lane"))
	refuse, _ := cluster.DecideStorageHeadroom(true, true, class)
	if !refuse {
		return false
	}
	f.refusals.mark(w, r, refusalStorageFull)
	w.Header().Set("Cache-Control", "no-store")
	params := map[string]any{}
	if f.headroom.dataDir != "" {
		params["path"] = f.headroom.dataDir
	}
	if h := f.headroom.current(); h.Valid() {
		params["available_bytes"] = h.AvailableBytes
		params["total_bytes"] = h.TotalBytes
		params["required_bytes"] = h.RequiredBytes
	}
	api.WriteError(w, http.StatusInsufficientStorage, messages.NewProductError(
		api.ErrorServerStorageFull,
		"the cluster leader's data directory storage is critically low; free disk space and retry",
		params,
	))
	return true
}

func (a *App) storageCritical() bool {
	if a == nil {
		return false
	}
	runtime, ok := a.ha.(*memberRuntime)
	if !ok || runtime.headroom == nil {
		return false
	}
	return runtime.headroom.storageFull()
}

// storageHeadroomBanners surfaces MEMBER_STORAGE_LOW and
// MEMBER_STORAGE_CRITICAL console banners to platform administrators from the
// leader's headroom snapshots (self + peers polled every 30 s).
type storageHeadroomBanners struct {
	headroom *memberStorageHeadroom
}

func (b *storageHeadroomBanners) Banners(_ context.Context, viewer auth.Claims) []dto.ConsoleBanner {
	if b == nil || b.headroom == nil || !viewer.PlatformAdministrator() {
		return nil
	}
	all := b.headroom.allHeadrooms()
	var out []dto.ConsoleBanner
	for _, snap := range all {
		var code, severity string
		switch snap.Headroom.Level {
		case cluster.HeadroomCritical:
			code, severity = messages.ErrorMemberStorageCritical, "danger"
		case cluster.HeadroomLow:
			code, severity = messages.ErrorMemberStorageLow, "warning"
		default:
			continue
		}
		p := messages.MemberStorageHeadroomParams{
			Member:         snap.MemberID,
			AvailableBytes: snap.Headroom.AvailableBytes,
			TotalBytes:     snap.Headroom.TotalBytes,
			RequiredBytes:  snap.Headroom.RequiredBytes,
		}
		out = append(out, dto.ConsoleBanner{
			ID:       fmt.Sprintf("member_storage_headroom_%d", snap.MemberID),
			Severity: severity,
			Message: dto.ProductMessage{
				Code:    code,
				Params:  p.Params(),
				Message: messages.MemberStorageHeadroomFallback(code, p),
			},
		})
	}
	return out
}

func (a *App) storageHeadroomBannerSource() api.BannerSource {
	if a == nil {
		return nil
	}
	runtime, ok := a.ha.(*memberRuntime)
	if !ok || runtime.headroom == nil {
		return nil
	}
	return &storageHeadroomBanners{headroom: runtime.headroom}
}
