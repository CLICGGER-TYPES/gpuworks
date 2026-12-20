//go:build linux && dqlite

package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// When memberForward observes that another member leads, it must immediately
// disallow and cancel reverse server_dial attempts and wake runLeaderController
// so leader-only workers stop without waiting out the 1 s poll interval
// (GWKS-818).
func TestStepDownDisablesServerDialAndWakesLeaderSupervisor(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "stepdown.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var leaderID atomic.Uint64
	leaderID.Store(7)
	st.SetLocalSchedulingLeader(func(context.Context) (bool, error) {
		return leaderID.Load() == 7, nil
	})
	st.SetDatabaseNodeLeader(func() cluster.NodeLeader {
		return cluster.NodeLeader{Known: true}
	})

	h := hub.New(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(h.StopSessions)
	h.SetClusterMember()

	forward := newMemberForward(slog.New(slog.NewTextHandler(io.Discard, nil)), nil, func(context.Context) (uint64, error) {
		return leaderID.Load(), nil
	}, h.SessionCount, h.DropSessions)
	// Mark the forwarder as routed with member ID 7.
	if err := forward.SetMemberSecureTransport(7, &tls.Config{MinVersion: tls.VersionTLS13},
		func(context.Context, uint64, string) (*tls.Config, error) {
			return &tls.Config{MinVersion: tls.VersionTLS13}, nil
		},
		func(context.Context, *x509.Certificate) error { return nil }); err != nil {
		t.Fatal(err)
	}
	a := &App{store: st, hub: h, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	rt := &memberRuntime{business: a, forward: forward, inferenceRole: new(inferenceRoleObservation)}
	a.ha = rt
	rt.attachEventStreamLeadership(a)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forward.CloseMemberSessions(context.Background()) })
	go func() { _ = forward.ServeMemberSessions(ln) }()
	// Wait for ServeMemberSessions to register f.server.
	for !forward.routed() {
		time.Sleep(5 * time.Millisecond)
	}

	// Start runLeaderController with a real 1 s supervision interval and wait
	// until the leader term is running.
	termStarted := make(chan struct{}, 1)
	termEnded := make(chan time.Time, 1)
	supCtx, stopSup := context.WithCancel(t.Context())
	supDone := make(chan struct{})
	go func() {
		defer close(supDone)
		a.runLeaderController(supCtx, nil, func(ctx context.Context) {
			select {
			case termStarted <- struct{}{}:
			default:
			}
			<-ctx.Done()
			termEnded <- time.Now()
		})
	}()
	t.Cleanup(func() { stopSup(); <-supDone })

	select {
	case <-termStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("leader term did not start")
	}
	if !a.allowsServerDial() {
		t.Fatal("leading member disallowed server_dial")
	}

	// Step down to member 9 and trigger an immediate forward observation.
	// runLeaderController's normal poll interval is 1 s; waking via
	// onLeaderLost must stop the leader term well before that interval.
	leaderID.Store(9)
	steppedAt := time.Now()
	forward.observeLeaderOnce(t.Context())

	if a.allowsServerDial() {
		t.Fatal("stepped-down member still allows server_dial after observing leader=9")
	}
	select {
	case endedAt := <-termEnded:
		if took := endedAt.Sub(steppedAt); took > 500*time.Millisecond {
			t.Fatalf("leader term ended %v after step-down observation, want prompt wake (< 500ms)", took)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("leader term did not stop after step-down")
	}
}
