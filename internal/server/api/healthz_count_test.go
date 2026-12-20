package api

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/version"
)

// stalledHealthRig is a router whose store cannot read: the test holds the
// only connection of an in-memory store, so every read waits in the
// connection pool, as reads do behind a database that stalls. started
// receives once each time a read begins.
func stalledHealthRig(t *testing.T) (http.Handler, <-chan struct{}) {
	t.Helper()
	st, err := store.Open(":memory:", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, _, err := st.CreateNodePending("node-a"); err != nil {
		t.Fatal(err)
	}
	h := Router(Deps{Store: st, Health: HealthHooks{SessionCount: func() int { return 2 }}})
	pool, err := st.DB().DB()
	if err != nil {
		t.Fatal(err)
	}
	held, err := pool.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	started := make(chan struct{}, 16)
	name := "test:health_count_started:" + t.Name()
	if err := st.DB().Callback().Query().Before("gorm:query").Register(name, func(*gorm.DB) {
		select {
		case started <- struct{}{}:
		default:
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DB().Callback().Query().Remove(name) })
	// The hold is real: a read with no deadline would wait for it.
	probe, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := pool.PingContext(probe); err == nil || err == sql.ErrConnDone {
		t.Fatalf("the held connection did not stall a read: %v", err)
	}
	return h, started
}

func serveWithin(t *testing.T, h http.Handler, req *http.Request, limit time.Duration) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, req)
	}()
	select {
	case <-done:
		return rec
	case <-time.After(limit):
		t.Fatalf("GET /healthz did not return within %s while the database stalled", limit)
		return nil
	}
}

// /healthz reports a live process. A node count the database cannot answer
// does not hold the probe past its bound, and the answer then leaves the
// counts out rather than reporting zero nodes.
func TestHealthzDoesNotWaitOnAStalledCount(t *testing.T) {
	saved := healthCountWait
	t.Cleanup(func() { healthCountWait = saved })
	healthCountWait = 50 * time.Millisecond
	h, started := stalledHealthRig(t)

	rec := serveWithin(t, h, httptest.NewRequest(http.MethodGet, "/healthz", nil), 10*time.Second)
	select {
	case <-started:
	default:
		t.Fatal("the probe never asked for the count")
	}
	want := `{"status":"ok","version":"` + version.Version + `","edition":"` + version.Edition + `"}` + "\n"
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" || rec.Body.String() != want {
		t.Fatalf("stalled count: %d %q %q, want 200 application/json %q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String(), want)
	}
}

// A request that ends while the count waits (a generation that is withdrawn
// cancels the requests it admitted) returns at once, so a drain waiting on
// it is not held by the database.
func TestHealthzReturnsWhenItsRequestEndsDuringTheCount(t *testing.T) {
	saved := healthCountWait
	t.Cleanup(func() { healthCountWait = saved })
	healthCountWait = time.Hour
	h, started := stalledHealthRig(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		<-started
		cancel()
	}()
	rec := serveWithin(t, h, httptest.NewRequest(http.MethodGet, "/healthz", nil).WithContext(ctx), 10*time.Second)
	if rec.Code != http.StatusOK || rec.Body.String() != `{"status":"ok","version":"`+version.Version+`","edition":"`+version.Edition+`"}`+"\n" {
		t.Fatalf("canceled during the count: %d %q", rec.Code, rec.Body.String())
	}
}

// A member whose node count cannot be read still gives its own answers on
// /api/v1/healthz; only the counts are left out, as on the public probe.
func TestMemberHealthKeepsTheAnswersWhenTheCountFails(t *testing.T) {
	saved := healthCountWait
	t.Cleanup(func() { healthCountWait = saved })
	healthCountWait = 50 * time.Millisecond
	r := newTokenRig(t, func(d *Deps) {
		d.Health.SessionCount = func() int { return 2 }
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers {
			return dto.MemberAnswers{Live: true, BusinessReady: true, EntryCandidate: true}
		}
	})
	// Hold the read pool's connections so the count waits, as behind a
	// database that stalls; the session check before it has already run.
	hold := func() {
		pool, err := r.st.DB().DB()
		if err != nil {
			t.Fatal(err)
		}
		var held []*sql.Conn
		for range 8 {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			conn, err := pool.Conn(ctx)
			cancel()
			if err != nil {
				break
			}
			held = append(held, conn)
		}
		t.Cleanup(func() {
			for _, conn := range held {
				_ = conn.Close()
			}
		})
	}
	name := "test:member_health_count_stall:" + t.Name()
	if err := r.st.DB().Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == "nodes" {
			hold()
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.st.DB().Callback().Query().Remove(name) })

	req := httptest.NewRequest(http.MethodGet, "/api/v1/healthz", nil)
	req.Header.Set("Authorization", "Bearer "+r.session)
	rec := serveWithin(t, r.h, req, 10*time.Second)
	want := `{"status":"ok","version":"` + version.Version + `","edition":"` + version.Edition + `","live":true,"business_ready":true,"schedulable":false,"entry_candidate":true}` + "\n"
	if rec.Code != http.StatusOK || rec.Body.String() != want || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("member with a failed count: %d %q %v, want %q", rec.Code, rec.Body.String(), rec.Header(), want)
	}
}

// When /api/v1/healthz receives an uncached platform token while the store
// cannot answer (e.g. minority member with expired token cache), auth fails
// within healthAuthWait as 503 SERVICE_UNAVAILABLE with Retry-After instead of
// hanging until the probe client times out (GWKS-963).
func TestMemberHealthBoundsUncachedPlatformTokenVerification(t *testing.T) {
	saved := healthAuthWait
	t.Cleanup(func() { healthAuthWait = saved })
	healthAuthWait = 60 * time.Millisecond

	st, err := store.Open(":memory:", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := Router(Deps{Store: st, Health: HealthHooks{
		MemberAnswers: func(context.Context) dto.MemberAnswers { return dto.MemberAnswers{Live: true} },
	}})
	pool, err := st.DB().DB()
	if err != nil {
		t.Fatal(err)
	}
	held, err := pool.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })

	req := httptest.NewRequest(http.MethodGet, "/api/v1/healthz", nil)
	req.Header.Set("Authorization", "Bearer gwp_uncached_token_for_stalled_store")
	start := time.Now()
	rec := serveWithin(t, h, req, 2*time.Second)
	elapsed := time.Since(start)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "2" {
		t.Fatalf("stalled platform token check = %d Retry-After=%q body=%s, want 503 Retry-After=2",
			rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	if elapsed > time.Second {
		t.Fatalf("stalled platform token check took %s, want bounded by healthAuthWait (%s)", elapsed, healthAuthWait)
	}
}
