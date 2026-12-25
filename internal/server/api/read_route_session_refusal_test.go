package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/rpccontext"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// refuseSessionChecksInHandlers makes the store refuse every read of the
// login sessions made on a context that carries a request's write ledger,
// that is from inside a route handler, the way a cluster member's store
// refuses a read cut off by a leader change. The route's own check, in the
// middleware before the ledger opens, reads as usual. It returns how many
// session reads there were, and how many of them it refused.
func refuseSessionChecksInHandlers(t *testing.T, st *store.Store) (reads, refused *atomic.Int64) {
	t.Helper()
	reads, refused = new(atomic.Int64), new(atomic.Int64)
	name := "test:" + t.Name()
	if err := st.DB().Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table != "management_sessions" {
			return
		}
		reads.Add(1)
		if rpccontext.LedgerFrom(tx.Statement.Context) != nil {
			refused.Add(1)
			_ = tx.AddError(storeLeaderChanging())
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DB().Callback().Query().Remove(name) })
	return reads, refused
}

// answerWithTheRoutesSignIn sends route with a login session while the
// store refuses any check of it made inside the handler, and requires the
// route's own answer: the handler reads the identity the route's check put
// on the request before the ledger opened (ADR 0147 decision 3 B: the
// session check is in the middleware, before the ledger), so the session is
// read once and the handler's ledger stays empty.
func answerWithTheRoutesSignIn(t *testing.T, ctx context.Context, route string) {
	t.Helper()
	key := http.MethodGet + " " + route
	if !readRoutes[key] {
		t.Fatalf("%s is not a read route", key)
	}
	rig, auths := ledgerRig(t, store.PlatformTokenRead, func(d *Deps) { d.Bus = d.Store.Bus })
	watch := watchLedgers(t)
	reads, refused := refuseSessionChecksInHandlers(t, rig.st)
	req := httptest.NewRequest(http.MethodGet, route, nil).WithContext(ctx)
	req.AddCookie(auths[0].cookie)
	rec := httptest.NewRecorder()
	rig.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: %d %s, want 200", key, rec.Code, rec.Body)
	}
	if got := refused.Load(); got != 0 {
		t.Errorf("%s: the handler checked the session again after its ledger opened (%d reads refused)", key, got)
	}
	if got := reads.Load(); got != 1 {
		t.Errorf("%s: the session was read %d times, want once, by the route's check", key, got)
	}
	opened, _, _, inside, _ := watch.seen()
	if opened != 1 || len(inside) != 0 {
		t.Errorf("%s: ledgers opened %d, sends %v; want one handler that sent nothing", key, opened, inside)
	}
}

// The console asks for its own account on every page: the answer is the
// account the route's check read, whatever the store says inside the
// handler.
func TestAuthMeAnswersWithTheSignInTheRouteChecked(t *testing.T) {
	answerWithTheRoutesSignIn(t, context.Background(), "/api/v1/auth/me")
}

// The console's event stream opens on the sign-in the route's check read;
// its own clock checks it again only while it is open, and that only ends
// the stream. The clock is held off here: only the opening is under test.
func TestEventsOpensWithTheSignInTheRouteChecked(t *testing.T) {
	old := streamAuthRecheck
	streamAuthRecheck = time.Hour
	t.Cleanup(func() { streamAuthRecheck = old })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	answerWithTheRoutesSignIn(t, ctx, "/api/v1/events")
}

// The web terminal is not a read route, so a store refusal inside its
// handler answers as an unknown outcome. Its own sign-in check before it
// opens the shell must therefore read the identity the route's check put on
// the request, not check the session again after the ledger opened: a
// leader change during that second read would tell the user that opening a
// terminal may have taken effect.
//
//	go test ./internal/server/api -run '^TestTheTerminalOpensWithTheSignInTheRouteChecked$' -count=1
func TestTheTerminalOpensWithTheSignInTheRouteChecked(t *testing.T) {
	rig, auths := ledgerRig(t, store.PlatformTokenRead)
	reads, refused := refuseSessionChecksInHandlers(t, rig.st)
	rec := auths[0].send(rig.h, http.MethodGet, "/api/v1/nodes/n1/terminal", "")
	if got := refused.Load(); got != 0 {
		t.Errorf("the terminal checked the session again after its ledger opened (%d reads refused): %d %s", got, rec.Code, rec.Body)
	}
	if got := reads.Load(); got != 1 {
		t.Errorf("the session was read %d times, want once, by the route's check", got)
	}
	if strings.Contains(rec.Body.String(), "CLUSTER_LEADER_CHANGING") {
		t.Errorf("the terminal answered the handler's session read: %d %s", rec.Code, rec.Body)
	}
}
