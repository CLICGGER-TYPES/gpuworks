package marketplace

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestReleaseReadIndependentOfBackgroundIndex(t *testing.T) {
	l := newReleaseLab(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	started := make(chan struct{})
	stopped := make(chan struct{})
	l.hook.Store(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != indexPath {
			return false
		}
		close(started)
		<-r.Context().Done()
		close(stopped)
		return true
	})
	done := make(chan error, 1)
	go func() { done <- l.p.refreshCatalog(ctx, l.ref.Hub, refreshNow) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("background sync did not reach the index")
	}
	v, err := l.p.PlanDetail(ctx, l.ref, dto.CommunityCatalogAccess{Account: 5})
	check(t, err)
	if got, ok := v.(dto.CommunityReleaseDetail); !ok || got.CommunityRelease != l.ref {
		t.Fatal("blocked behind the background index")
	}
	cancel()
	if !errors.Is(<-done, context.Canceled) {
		t.Fatal("background read did not cancel")
	}
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("last caller left the Hub request running")
	}
	if paths := l.requests(); len(paths) != 7 || !slices.Equal(paths[:6], []string{keysPath, revPath, indexPath, keysPath, revPath, l.manifest}) {
		t.Fatal(paths)
	}
}

func TestReleaseFlightIsolatesCallers(t *testing.T) {
	l := newReleaseLab(t)
	s := l.p.catalog
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	first, stop := context.WithCancel(ctx)
	defer stop()
	started, finish := make(chan struct{}), make(chan struct{})
	var once sync.Once
	l.hook.Store(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == l.manifest {
			once.Do(func() { close(started) })
			select {
			case <-finish:
			case <-r.Context().Done():
				return true
			}
		}
		return false
	})
	leader := make(chan error, 1)
	go func() {
		_, err := s.resolveRelease(first, l.ref, releaseOptions{account: 42, display: true})
		leader <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("missing first read")
	}
	type result struct {
		v      dto.CommunityResolvedDetail
		deploy bool
		err    error
	}
	const callers = 8
	replies := make(chan result, callers)
	for i := range callers {
		go func() {
			access := dto.CommunityCatalogAccess{Account: uint(i + 1), Deploy: i%2 == 0}
			v, err := l.p.PlanDetail(ctx, l.ref, access)
			replies <- result{v, access.Deploy, err}
		}()
	}
	for {
		s.reads.mu.Lock()
		f := s.reads.active[releaseReadKey{CommunityRelease: l.ref, display: true}]
		joined := f != nil && f.waiters == callers+1
		s.reads.mu.Unlock()
		if joined {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("callers did not join the same flight")
		}
		runtime.Gosched()
	}
	stop()
	if !errors.Is(<-leader, context.Canceled) {
		t.Fatal("leader did not cancel")
	}
	close(finish)
	for range callers {
		r := <-replies
		check(t, r.err)
		v, ok := r.v.(dto.CommunityReleaseDetail)
		if !ok || v.Display == nil || v.CommunityRelease != l.ref || (v.Checks.DeploymentPermission.State == "match") != r.deploy {
			t.Fatal("caller inherited another session's state")
		}
	}
	reads := []string{keysPath, revPath, l.manifest}
	if paths := l.requests(); len(paths) != 4 || !slices.Equal(paths[:3], reads) || paths[3] != "/api/v1/plans/P2/display?release_id="+l.ref.ReleaseID {
		t.Fatal("concurrent readers repeated public requests", paths)
	}
	if _, err := l.fetch(ctx); err != nil {
		t.Fatal(err)
	}
	if paths := l.requests(); !slices.Equal(paths[len(paths)-3:], reads) {
		t.Fatal("completed flight reused")
	}
}

func TestReleaseBudgetPerUserAndHub(t *testing.T) {
	l := newReleaseLab(t)
	ctx := t.Context()
	l.hook.Store(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == keysPath {
			w.WriteHeader(503)
			return true
		}
		return false
	})
	call := func(account uint, id, code string) {
		t.Helper()
		ref := l.ref
		ref.ReleaseID = id
		_, err := l.p.PlanDetail(ctx, ref, dto.CommunityCatalogAccess{Account: account})
		checkCatalogError(t, err, code)
	}
	for account := uint(1); account <= 5; account++ {
		for range 12 {
			call(account, "R20", messages.ErrorCommunityUnavailable)
		}
		call(account, "R21", messages.ErrorTooManyRequests)
	}
	call(6, "R22", messages.ErrorTooManyRequests)
	if len(l.requests()) != 60 {
		t.Fatal("unbounded outbound reads")
	}
	l.p.catalog.now = func() time.Time { return testNow.Add(time.Minute) }
	call(1, "R21", messages.ErrorCommunityUnavailable)
	if len(l.requests()) != 61 {
		t.Fatal("budget did not reset")
	}
}
