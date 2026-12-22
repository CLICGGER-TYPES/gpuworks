//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/obsreplica"
)

// serveObsSync serves /_member/obs-sync/<origin>/<store> and
// /_member/obs-sync/stats for admitted member own-calls only (ADR 0155).
func (f *memberForward) serveObsSync(w http.ResponseWriter, r *http.Request) {
	if memberCallOf(r.Context()) != memberCallOwn {
		http.NotFound(w, r)
		return
	}
	f.mu.Lock()
	h := f.obsSync
	f.mu.Unlock()
	if h == nil {
		http.Error(w, "observability replica receiver is not ready", http.StatusServiceUnavailable)
		return
	}
	h.ServeHTTP(w, r)
}

// sendObsSync sends one live observability sync request to peerID over the
// mTLS member route, reusing memberForward's certificate-pinned peer transport.
func (f *memberForward) sendObsSync(ctx context.Context, peerID uint64, method, path string, body []byte, contentEncoding string) (int, []byte, error) {
	f.mu.Lock()
	configured := f.peerTLS != nil
	f.mu.Unlock()
	if !configured {
		return 0, nil, ErrMemberRouteNotReady
	}
	proxy := f.proxyTo(peerID)
	if proxy == nil {
		return 0, nil, fmt.Errorf("%w: member %d has no route", ErrMemberUnreachable, peerID)
	}
	f.mu.Lock()
	address := f.routes[peerID]
	f.mu.Unlock()

	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+address+path, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	if contentEncoding != "" {
		req.Header.Set("Content-Encoding", contentEncoding)
	}
	resp, err := proxy.Transport.RoundTrip(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: member %d: %v", ErrMemberUnreachable, peerID, err)
	}
	defer func() { _ = resp.Body.Close() }()

	out, err := io.ReadAll(io.LimitReader(resp.Body, obsreplica.MaxStatsSnapshotBytes+1))
	if err != nil {
		return 0, nil, fmt.Errorf("%w: member %d: %v", ErrMemberUnreachable, peerID, err)
	}
	return resp.StatusCode, out, nil
}

func (m *memberRoute) sendObsSync(ctx context.Context, peerID uint64, method, path string, body []byte, contentEncoding string) (int, []byte, error) {
	if m == nil {
		return 0, nil, ErrMemberRouteNotReady
	}
	forward := m.current.Load()
	if forward == nil {
		return 0, nil, ErrMemberRouteNotReady
	}
	return forward.sendObsSync(ctx, peerID, method, path, body, contentEncoding)
}

func headroomStateOf(h cluster.StorageHeadroom) obsreplica.HeadroomState {
	if !h.Valid() {
		return obsreplica.HeadroomState{Level: obsreplica.HeadroomOK}
	}
	return obsreplica.HeadroomState{
		Level:          string(h.Level),
		AvailableBytes: h.AvailableBytes,
		HasAvailable:   true,
		RequiredBytes:  h.RequiredBytes,
	}
}

// attachObsSync wires this member's obs-replicas/ headroom guard and
// /_member/obs-sync/ HTTP receiver onto runtime.forward.
func (r *memberRuntime) attachObsSync(a *App) {
	if r == nil || r.forward == nil || a == nil || a.obs == nil || a.obs.replicas == nil {
		return
	}
	log := a.log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	var hrFn func() obsreplica.HeadroomState
	if r.headroom != nil {
		hrFn = func() obsreplica.HeadroomState {
			return headroomStateOf(r.headroom.current())
		}
	}
	guard := obsreplica.NewGuard(obsreplica.GuardConfig{
		Pool:     a.obs.replicas,
		StatFS:   diagnostics.FilesystemUsage,
		Headroom: hrFn,
		Log:      log,
	})
	if a.obs.guard != nil {
		a.obs.guard.Stop()
	}
	a.obs.guard = guard
	if r.headroom != nil {
		r.headroom.setSampleObserver(func(ctx context.Context, h cluster.StorageHeadroom) {
			guard.OnHeadroomLevel(ctx, headroomStateOf(h))
		})
	}
	selfID := func() uint64 {
		if r.forward != nil {
			if id := r.forward.memberID(); id != 0 {
				return id
			}
		}
		if a.store != nil {
			if route, ok := a.store.ClusterSessionRoute(); ok {
				return route.ID
			}
		}
		return 0
	}
	dataDir := a.obs.replicas.DataDir()
	recv := obsreplica.NewReceiver(selfID, dataDir, a.obs.replicas, guard, log)
	r.forward.mu.Lock()
	r.forward.obsSync = recv
	r.forward.mu.Unlock()
}

func (a *App) buildObsReplicator() *obsreplica.Replicator {
	if a == nil || a.obs == nil {
		return nil
	}
	runtime, ok := a.ha.(*memberRuntime)
	if !ok || !runtime.clusterMember() {
		return nil
	}
	log := a.log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	selfID := func() uint64 {
		if runtime.route != nil {
			if f := runtime.route.current.Load(); f != nil {
				if id := f.memberID(); id != 0 {
					return id
				}
			}
		}
		if runtime.forward != nil {
			if id := runtime.forward.memberID(); id != 0 {
				return id
			}
		}
		if a.store != nil {
			if route, ok := a.store.ClusterSessionRoute(); ok {
				return route.ID
			}
		}
		return 0
	}
	membersFn := func(ctx context.Context) ([]uint64, error) {
		members, err := a.dataMembers(ctx)
		if err != nil {
			return nil, err
		}
		ids := make([]uint64, 0, len(members))
		for _, m := range members {
			if m.ID != 0 {
				ids = append(ids, m.ID)
			}
		}
		return ids, nil
	}
	sendFn := func(ctx context.Context, peerID uint64, method, path string, body []byte, contentEncoding string) (int, []byte, error) {
		if runtime.route != nil {
			return runtime.route.sendObsSync(ctx, peerID, method, path, body, contentEncoding)
		}
		if runtime.forward != nil {
			return runtime.forward.sendObsSync(ctx, peerID, method, path, body, contentEncoding)
		}
		return 0, nil, ErrMemberRouteNotReady
	}
	var dataDir string
	if a.obs.replicas != nil {
		dataDir = a.obs.replicas.DataDir()
	}
	cfg := obsreplica.ReplicatorConfig{
		SelfID:  selfID,
		Members: membersFn,
		DataDir: dataDir,
		Metrics: a.obs.fan.Metrics,
		Logs:    a.obs.fan.Logs,
		UX:      a.obs.fan.Requests,
		Send:    sendFn,
		Log:     log,
	}
	if a.ops != nil {
		cfg.Stats = a.ops.Stats()
	}
	return obsreplica.NewReplicator(cfg)
}

// runObsReplication runs this cluster member's live 2-copy observability
// replication and stats.db catch-up worker until ctx ends (ADR 0155). On a
// standalone single server it returns immediately.
func (a *App) runObsReplication(ctx context.Context) {
	rep := a.buildObsReplicator()
	if rep == nil {
		return
	}
	stop := rep.Start(ctx)
	defer stop()
	<-ctx.Done()
}
