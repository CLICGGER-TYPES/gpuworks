//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/testport"
)

type closedFactsClassifySession struct {
	*closedFactsRouteSession
	classify func(context.Context) (*store.Store, bool, error)
}

func (s *closedFactsClassifySession) OpenClassifiedStore(ctx context.Context, _ *bus.Bus) (*store.Store, bool, error) {
	return s.classify(ctx)
}

func TestClosedFactsListenerSwapsInPlaceWithoutClosingOrReopeningSocket(t *testing.T) {
	f := newClosedFactsTLSFixture(t)
	f.bundle.info.ListenAddress = testport.Address(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(release) }) }
	defer finish()
	f.session.hold = func(ctx context.Context) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	old := f.start(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = old.Close(ctx)
	})
	a := newWaitingClosedMemberApp(&memberRuntime{member: closedMember{cfg: Config{Addr: "127.0.0.1:0"}, log: nil}}, f.session)
	a.enrollment = old
	handler, err := closedQuorumFactsHandler(f.bundle, f.session, old.materialRequests, nil)
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.Post(enrollment.ClusterQuorumFactsPath, handler)
	prepared, err := newEnrollmentServer(f.bundle.info.ListenAddress, router, f.bundle.tls, nil)
	if err != nil {
		t.Fatal(err)
	}
	prepared.materialRequests = old.materialRequests
	prepared.materialReceiver, err = newMaterialReceiver(t.TempDir(), 7)
	if err != nil {
		t.Fatal(err)
	}
	client := f.client(t, &f.requesterPair)
	outcome := make(chan error, 1)
	go func() {
		response, body, err := closedFactsRouteRequest(t, client, old, http.MethodPost, enrollment.ClusterQuorumFactsPath, closedFactsRouteBody)
		if err != nil {
			outcome <- err
			return
		}
		if response.StatusCode != http.StatusOK {
			outcome <- errors.New("in-flight facts failed during in-place swap: " + string(body))
			return
		}
		outcome <- nil
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("original signed reader not entered")
	}
	// ADR 0109 decision 19: replacing closed enrollment swaps router, TLS, and
	// receiver in place on the running listener without closing or reopening
	// the socket, so in-flight requests continue uninterrupted.
	if err := a.replaceClosedEnrollment(t.Context(), prepared); err != nil {
		t.Fatalf("in-place closed enrollment swap failed: %v", err)
	}
	if a.enrollment != old || prepared.run != nil || old.materialReceiver != prepared.materialReceiver {
		t.Fatal("in-place swap replaced the running listener instead of updating it")
	}
	finish()
	select {
	case err := <-outcome:
		if err != nil {
			t.Fatalf("in-flight request failed across in-place swap: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight handler did not complete")
	}
	f.session.mu.Lock()
	f.session.hold = nil
	f.session.mu.Unlock()
	response, body, err := closedFactsRouteRequest(t, client, old, http.MethodPost, enrollment.ClusterQuorumFactsPath, closedFactsRouteBody)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("swapped listener lost fixed facts route response=%v body=%s err=%v", response, body, err)
	}
	if _, err := enrollment.DecodeClusterQuorumFacts(body); err != nil {
		t.Fatal(err)
	}
	// TLS config switched live via GetConfigForClient from
	// RequireAndVerifyClientCert to VerifyClientCertIfGiven while the route
	// still requires a client certificate inside the handler.
	response, _, err = closedFactsRouteRequest(t, f.client(t, nil), old, http.MethodPost, enrollment.ClusterQuorumFactsPath, closedFactsRouteBody)
	if err != nil || response.StatusCode != http.StatusForbidden {
		t.Fatalf("material optional TLS/client auth did not switch live: %v %v", response, err)
	}
}

func TestClosedFactsListenerLifecycleStartsBeforeClassificationAndCleansEachRun(t *testing.T) {
	f := newClosedFactsTLSFixture(t)
	entered := make(chan struct{}, 2)
	session := &closedFactsClassifySession{closedFactsRouteSession: f.session, classify: func(ctx context.Context) (*store.Store, bool, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return nil, false, ctx.Err()
	}}
	a := newWaitingClosedMemberApp(&memberRuntime{member: closedMember{cfg: Config{Addr: "127.0.0.1:0"}, log: nil}}, session)
	if err := a.prepareClosedFactsListener(f.bundle); err != nil {
		t.Fatal(err)
	}
	original := a.enrollment
	if original.run != nil {
		t.Fatal("constructor started facts")
	}
	for i := 0; i < 2; i++ {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- a.runJoinedMaterialLifecycle(ctx, time.Minute) }()
		select {
		case <-entered:
		case <-time.After(time.Second):
			cancel()
			t.Fatal("classification did not enter")
		}
		response, body, err := closedFactsRouteRequest(t, f.client(t, &f.requesterPair), original, http.MethodPost, enrollment.ClusterQuorumFactsPath, closedFactsRouteBody)
		if err != nil || response.StatusCode != http.StatusOK {
			cancel()
			t.Fatalf("facts unavailable during classification wait: %v %s %v", response, body, err)
		}
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("classification cleanup did not return")
		}
		if a.enrollment != original || a.joinedRaft != session || a.store != nil {
			t.Fatal("Run replaced original ownership")
		}
		if err := original.Wait(); err != nil {
			t.Fatal(err)
		}
		original.materialRequests.mu.Lock()
		closed, active := original.materialRequests.closed, original.materialRequests.active
		original.materialRequests.mu.Unlock()
		if !closed || active != 0 {
			t.Fatalf("Run cleanup left tracked work: closed=%v active=%d", closed, active)
		}
	}
}

func TestClosedFactsListenerLifecycleCleansClassificationFailure(t *testing.T) {
	f := newClosedFactsTLSFixture(t)
	failure := errors.New("actual classification fixture failure")
	session := &closedFactsClassifySession{closedFactsRouteSession: f.session, classify: func(context.Context) (*store.Store, bool, error) { return nil, false, failure }}
	a := newWaitingClosedMemberApp(&memberRuntime{member: closedMember{cfg: Config{Addr: "127.0.0.1:0"}, log: nil}}, session)
	if err := a.prepareClosedFactsListener(f.bundle); err != nil {
		t.Fatal(err)
	}
	original := a.enrollment
	if err := a.runJoinedMaterialLifecycle(t.Context(), time.Minute); !errors.Is(err, failure) {
		t.Fatalf("classification cause lost: %v", err)
	}
	if original.run == nil {
		t.Fatal("facts not started before classification")
	}
	if err := original.Wait(); err != nil {
		t.Fatal(err)
	}
	original.materialRequests.mu.Lock()
	closed := original.materialRequests.closed
	original.materialRequests.mu.Unlock()
	if !closed || a.enrollment != original {
		t.Fatal("failure cleanup lost original tracker")
	}
}

func TestClosedFactsListenerMissingCoordinatesKeepsHealthOnly(t *testing.T) {
	for _, missing := range []string{"origin", "listener"} {
		t.Run(missing, func(t *testing.T) {
			f := newClosedFactsTLSFixture(t)
			if missing == "origin" {
				f.bundle.info.PublicURL = ""
			} else {
				f.bundle.info.ListenAddress = ""
			}
			a := newWaitingClosedMemberApp(&memberRuntime{member: closedMember{cfg: Config{Addr: "127.0.0.1:0"}, log: nil}}, f.session)
			if err := a.prepareClosedFactsListener(f.bundle); err != nil {
				t.Fatal(err)
			}
			if a.enrollment != nil || a.store != nil || a.joinedRaft != f.session {
				t.Fatal("missing coordinates manufactured owner")
			}
		})
	}
}
