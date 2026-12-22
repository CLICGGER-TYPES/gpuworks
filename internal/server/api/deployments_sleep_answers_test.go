package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/lifecycle"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	sleepNoRow         = `{"code":"NOT_FOUND","error":"not found"}`
	sleepLookupFailed  = `{"code":"NOT_FOUND","error":"injected read failure"}`
	sleepReadFailed    = `{"code":"INTERNAL_ERROR","error":"injected read failure"}`
	sleepBadLevel      = `{"code":"SLEEP_INVALID_LEVEL","error":"sleep level must be 1 or 2","params":{"level":"3"}}`
	sleepBadMode       = `{"code":"SLEEP_INVALID_MODE","error":"sleep mode must be wait or abort","params":{"mode":"keep"}}`
	sleepBadChoice     = `{"code":"SLEEP_INVALID_WAKE_ON_REQUEST","error":"wake_on_request must be true or false","params":{"wake_on_request":"maybe"}}`
	sleepBadBool       = `{"code":"BAD_REQUEST","error":"strconv.ParseBool: parsing \"maybe\": invalid syntax"}`
	sleepNotEnabled    = `{"code":"SLEEP_NOT_ENABLED","error":"sleep mode was not enabled for this deployment","params":{"engine":"vllm"}}`
	sleepNotPD         = `{"code":"PD_NOT_PD","error":"deployment is not PD disaggregated"}`
	sleepTermNotReady  = `{"code":"SLEEP_TERM_NOT_READY","error":"leader failover is still finishing; try again in a moment","retry":true}`
	sleepNewcomer      = `{"status":"sleeping","level":1,"mode":"wait","wake_on_request":false}`
	sleepNewcomerAlone = `{"status":"sleeping","level":1,"mode":"wait","instances":["newcomer-1"],"wake_on_request":false}`
	sleeperWaits       = `{"status":"waiting","woken":[],"waiting":["sleeper-1"],"yielded":[],"yielded_held":[]}`
	sleeperYielded     = `{"status":"waiting","woken":[],"waiting":["sleeper-1"],"yielded":["newcomer"],"yielded_held":["newcomer"]}`
)

// lockHeld reports whether the order lock is taken.
func lockHeld(orders *lifecycle.Orders) bool {
	free := make(chan struct{})
	go func() {
		orders.Lock()()
		close(free)
	}()
	select {
	case <-free:
		return false
	case <-time.After(100 * time.Millisecond):
		return true
	}
}

// answerLock records whether the order lock is held as the answer is written.
type answerLock struct {
	*httptest.ResponseRecorder
	orders *lifecycle.Orders
	held   bool
}

func (w *answerLock) WriteHeader(status int) {
	w.held = lockHeld(w.orders)
	w.ResponseRecorder.WriteHeader(status)
}

// orderAs calls handler on a deployment and an instance as claims' user, the
// way the router does.
func orderAs(claims auth.Claims, handler http.HandlerFunc, w http.ResponseWriter, id uint, uuid, query string) {
	req := httptest.NewRequest(http.MethodPost, "/"+query, nil)
	req = req.WithContext(chiRouteContext(req.Context(), map[string]string{"id": jsonOfUint(id), "uuid": uuid}))
	handler(beforeHandler(w), as(req, claims))
}

var carolOrders = auth.Claims{UserID: 1, Username: "carol", Role: "admin"}

func wantOrder(t *testing.T, handler http.HandlerFunc, id uint, uuid, query string, status int, answer string) {
	t.Helper()
	rec := httptest.NewRecorder()
	orderAs(carolOrders, handler, rec, id, uuid, query)
	if rec.Code != status || strings.TrimSpace(rec.Body.String()) != answer {
		t.Fatalf("%s = %d %s, want %d %s", query, rec.Code, rec.Body, status, answer)
	}
}

// orderTimeline is the sleep and wake orders on a deployment's timeline, each
// as its kind, code and params less the nodes the store adds to them.
func orderTimeline(t *testing.T, st *store.Store, id uint) []string {
	t.Helper()
	events, err := st.DeploymentEvents(id, 100)
	if err != nil {
		t.Fatal(err)
	}
	orders := []string{store.EventSleepOrdered, store.EventWakeOrdered, store.EventSleepHoldReleased, store.EventYieldedForWake, "WAKE_WAITING"}
	out := []string{}
	for _, ev := range events {
		if !slices.Contains(orders, ev.Code) {
			continue
		}
		var params map[string]any
		if err := json.Unmarshal([]byte(ev.Data), &params); err != nil {
			t.Fatalf("%s %q: %v", ev.Code, ev.Data, err)
		}
		delete(params, store.EventParamNodeUUIDs)
		out = append(out, ev.Kind+" "+ev.Code+" "+jsonOf(t, params))
	}
	return out
}

func wantOrderTimeline(t *testing.T, st *store.Store, id uint, want ...string) {
	t.Helper()
	if got := orderTimeline(t, st, id); !slices.Equal(got, want) {
		t.Fatalf("timeline = %q, want %q", got, want)
	}
}

// wantUntouched checks that a refused order left the fixture as it was made:
// the sleeper asleep and held, the newcomer awake, nothing waiting, nothing
// recorded.
func (f wakeWaitFixture) wantUntouched(t *testing.T) {
	t.Helper()
	if a, b := sleepIntent(t, f.st, "sleeper-1"), sleepIntent(t, f.st, "newcomer-1"); a != 1 || b != 0 {
		t.Fatalf("intents = %d/%d, want 1/0", a, b)
	}
	if a, b := mustDeployment(t, f.st, f.sleeper.ID).DesiredSleep, mustDeployment(t, f.st, f.newcomer.ID).DesiredSleep; a != 1 || b != 0 {
		t.Fatalf("deployment orders = %d/%d, want 1/0", a, b)
	}
	if !heldOf(t, f.st, "sleeper-1") || f.waitingSince(t, "sleeper-1") != nil {
		t.Fatal("a refused order lifted the sleeper's hold or left it waiting")
	}
	wantOrderTimeline(t, f.st, f.sleeper.ID)
	wantOrderTimeline(t, f.st, f.newcomer.ID)
}

// Which of a request is read before the order lock is taken and which after,
// and that the lock is held until the answer is written: a sleep reads all of
// its parameters under it, a wake how it is to wake before it, and the end of
// a wait looks the deployment up before it.
func TestSleepAndWakeOrdersHoldTheLock(t *testing.T) {
	const missing = 9999
	for _, tc := range []struct {
		name    string
		handler func(*apiHandlers) http.HandlerFunc
		sleeper bool // the order is for the sleeper rather than the newcomer
		id      uint // of a deployment that does not exist, when set
		uuid    string
		query   string
		status  int
		answer  string // not compared when empty
		held    bool
	}{
		{"sleep, bad level", sleepHandler, false, missing, "", "?level=3&mode=keep", 400, sleepBadLevel, true},
		{"sleep, bad mode", sleepHandler, false, missing, "", "?mode=keep", 400, sleepBadMode, true},
		{"sleep, missing", sleepHandler, false, missing, "", "?wake_on_request=maybe", 404, sleepNoRow, true},
		{"sleep, bad choice", sleepHandler, false, 0, "", "?wake_on_request=maybe&role=x", 400, sleepBadChoice, true},
		{"sleep, a role", sleepHandler, false, 0, "", "?role=x", 400, sleepNotPD, true},
		{"sleep", sleepHandler, false, 0, "", "", 200, sleepNewcomer, true},
		{"wake, bad partial", wakeHandler, true, missing, "", "?partial=maybe&yield_level=3", 400, sleepBadBool, false},
		{"wake, bad wait", wakeHandler, true, missing, "", "?wait=maybe&yield_level=3", 400, sleepBadBool, false},
		{"wake, bad yield", wakeHandler, true, missing, "", "?yield=maybe", 400, sleepBadBool, false},
		{"wake, bad yield level", wakeHandler, true, missing, "", "?yield=true&yield_level=3", 400, sleepBadLevel, false},
		{"wake, missing", wakeHandler, true, missing, "", "", 404, sleepNoRow, true},
		{"yielding wake, missing", wakeHandler, true, missing, "", "?yield=true", 404, sleepNoRow, true},
		{"wake, a role", wakeHandler, true, 0, "", "?role=x", 400, sleepNotPD, true},
		{"wake, refused", wakeHandler, true, 0, "", "", 409, "", true},
		{"wake, waiting", wakeHandler, true, 0, "", "?wait=true", 202, sleeperWaits, true},
		{"wake, yielding", wakeHandler, true, 0, "", "?yield=true", 202, sleeperYielded, true},
		{"release, missing", releaseHandler, true, missing, "", "", 404, sleepNoRow, true},
		{"release", releaseHandler, true, 0, "", "", 200, `{"released":["sleeper-1"]}`, true},
		{"end waiting, missing", endWaitingHandler, true, missing, "", "", 404, sleepNoRow, false},
		{"end waiting", endWaitingHandler, true, 0, "", "", 200, `{"items":[],"total":0}`, true},
		{"replica sleep, bad level", sleepReplicaHandler, false, 0, "none", "?level=3", 400, sleepBadLevel, true},
		{"replica sleep, missing", sleepReplicaHandler, false, 0, "none", "?wake_on_request=maybe", 404, sleepNoRow, true},
		{"replica sleep, bad choice", sleepReplicaHandler, false, 0, "newcomer-1", "?wake_on_request=maybe", 400, sleepBadChoice, true},
		{"replica sleep", sleepReplicaHandler, false, 0, "newcomer-1", "", 200, sleepNewcomerAlone, true},
		{"replica wake, bad wait", wakeReplicaHandler, true, 0, "none", "?wait=maybe", 400, sleepBadBool, false},
		{"replica wake, missing", wakeReplicaHandler, true, 0, "none", "", 404, sleepNoRow, true},
		{"replica wake, refused", wakeReplicaHandler, true, 0, "sleeper-1", "", 409, "", true},
		{"replica wake, waiting", wakeReplicaHandler, true, 0, "sleeper-1", "?wait=true", 202, sleeperWaits, true},
		{"replica wake, yielding", wakeReplicaHandler, true, 0, "sleeper-1", "?yield=true", 202, sleeperYielded, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWakeWaitFixture(t, true)
			id := tc.id
			switch {
			case id != 0:
			case tc.sleeper:
				id = f.sleeper.ID
			default:
				id = f.newcomer.ID
			}
			w := &answerLock{ResponseRecorder: httptest.NewRecorder(), orders: f.h.orders()}
			orderAs(carolOrders, tc.handler(f.h), w, id, tc.uuid, tc.query)
			if w.Code != tc.status || tc.answer != "" && strings.TrimSpace(w.Body.String()) != tc.answer {
				t.Fatalf("%d %s, want %d %s", w.Code, w.Body, tc.status, tc.answer)
			}
			if w.held != tc.held {
				t.Fatalf("the order lock was held at the answer: %v, want %v", w.held, tc.held)
			}
			if lockHeld(f.h.orders()) {
				t.Fatal("the order lock is still held after the answer")
			}
			if tc.status >= 400 {
				f.wantUntouched(t)
			}
		})
	}
}

func sleepHandler(h *apiHandlers) http.HandlerFunc        { return h.sleepDeployment }
func wakeHandler(h *apiHandlers) http.HandlerFunc         { return h.wakeDeployment }
func releaseHandler(h *apiHandlers) http.HandlerFunc      { return h.releaseSleepHold }
func endWaitingHandler(h *apiHandlers) http.HandlerFunc   { return h.endWakeWaiting }
func sleepReplicaHandler(h *apiHandlers) http.HandlerFunc { return h.sleepInstance }
func wakeReplicaHandler(h *apiHandlers) http.HandlerFunc  { return h.wakeInstance }

// While the leadership term has not begun, a sleep and a yielding wake answer
// the retryable refusal before they look anything up; a wake that does not
// yield, a release and the end of a wait take the plain lock and go on.
func TestOnlySleepAndYieldWaitForTheTerm(t *testing.T) {
	wait := sleepTermReadyWait
	sleepTermReadyWait = 5 * time.Millisecond
	t.Cleanup(func() { sleepTermReadyWait = wait })
	const missing = 9999
	for _, tc := range []struct {
		name    string
		handler func(*apiHandlers) http.HandlerFunc
		id      uint // the sleeper's when 0
		uuid    string
		query   string
		status  int
		answer  string
	}{
		{"sleep", sleepHandler, missing, "", "?level=3", 503, sleepTermNotReady},
		{"replica sleep", sleepReplicaHandler, 0, "none", "?level=3", 503, sleepTermNotReady},
		{"yielding wake", wakeHandler, missing, "", "?yield=true", 503, sleepTermNotReady},
		{"yielding wake, bad partial", wakeHandler, 0, "", "?yield=true&partial=maybe", 400, sleepBadBool},
		{"yielding wake, bad level", wakeHandler, 0, "", "?yield=true&yield_level=3", 400, sleepBadLevel},
		{"yielding replica wake", wakeReplicaHandler, 0, "none", "?yield=true", 503, sleepTermNotReady},
		{"wake", wakeHandler, missing, "", "", 404, sleepNoRow},
		{"waiting wake", wakeHandler, 0, "", "?wait=true&yield=false", 202, sleeperWaits},
		{"waiting replica wake", wakeReplicaHandler, 0, "sleeper-1", "?wait=true", 202, sleeperWaits},
		{"release", releaseHandler, 0, "", "", 200, `{"released":["sleeper-1"]}`},
		{"end waiting", endWaitingHandler, 0, "", "", 200, `{"items":[],"total":0}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWakeWaitFixture(t, true)
			f.h.d.Orders = &lifecycle.Orders{}
			f.h.d.Orders.RequireTerm()
			id := tc.id
			if id == 0 {
				id = f.sleeper.ID
			}
			rec := httptest.NewRecorder()
			orderAs(carolOrders, tc.handler(f.h), rec, id, tc.uuid, tc.query)
			if rec.Code != tc.status || strings.TrimSpace(rec.Body.String()) != tc.answer {
				t.Fatalf("%d %s, want %d %s", rec.Code, rec.Body, tc.status, tc.answer)
			}
			retry, reason := "", ""
			if tc.status == http.StatusServiceUnavailable {
				retry, reason = "1", "controller_term_starting"
			}
			if got := rec.Header().Get("Retry-After"); got != retry {
				t.Fatalf("Retry-After = %q, want %q", got, retry)
			}
			if got := rec.Header().Get("X-Gpuworks-Refusal"); got != reason {
				t.Fatalf("X-Gpuworks-Refusal = %q, want %q", got, reason)
			}
			if tc.status >= 400 {
				f.wantUntouched(t)
			}
		})
	}
}

// A deployment that cannot be read answers as a missing one, instances or
// nodes that cannot be read as a server failure, and nothing is written or
// recorded.
func TestSleepAndWakeStoreFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		table   string
		handler func(*apiHandlers) http.HandlerFunc
		sleeper bool
		uuid    string
		query   string
		status  int
		answer  string
	}{
		{"sleep", "deployments", sleepHandler, false, "", "", 404, sleepLookupFailed},
		{"wake", "deployments", wakeHandler, true, "", "", 404, sleepLookupFailed},
		{"release", "deployments", releaseHandler, true, "", "", 404, sleepLookupFailed},
		{"end waiting", "deployments", endWaitingHandler, true, "", "", 404, sleepLookupFailed},
		{"replica sleep", "deployments", sleepReplicaHandler, false, "newcomer-1", "", 404, sleepLookupFailed},
		{"replica wake", "deployments", wakeReplicaHandler, true, "sleeper-1", "", 404, sleepLookupFailed},
		{"sleep", "instances", sleepHandler, false, "", "", 500, sleepReadFailed},
		{"sleep by role, refused first", "instances", sleepHandler, false, "", "?role=x", 400, sleepNotPD},
		{"wake", "instances", wakeHandler, true, "", "", 500, sleepReadFailed},
		{"wake by role, read first", "instances", wakeHandler, true, "", "?role=x", 500, sleepReadFailed},
		{"waiting wake", "instances", wakeHandler, true, "", "?wait=true", 500, sleepReadFailed},
		{"release", "instances", releaseHandler, true, "", "", 500, sleepReadFailed},
		{"end waiting", "instances", endWaitingHandler, true, "", "", 500, sleepReadFailed},
		{"replica sleep", "instances", sleepReplicaHandler, false, "newcomer-1", "", 404, sleepLookupFailed},
		{"replica wake", "instances", wakeReplicaHandler, true, "sleeper-1", "", 404, sleepLookupFailed},
		{"sleep", "nodes", sleepHandler, false, "", "", 500, `{"code":"INTERNAL_ERROR","error":"load sleep target node %d: injected read failure"}`},
	} {
		t.Run(tc.name+", "+tc.table, func(t *testing.T) {
			f := newWakeWaitFixture(t, true)
			id := f.newcomer.ID
			if tc.sleeper {
				id = f.sleeper.ID
			}
			broken := true
			failReads(t, f.st, tc.table, &broken)
			wantOrder(t, tc.handler(f.h), id, tc.uuid, tc.query, tc.status, strings.Replace(tc.answer, "%d", fmt.Sprint(f.node.ID), 1))
			broken = false
			f.wantUntouched(t)
		})
	}
}

// The timeline entry of each order: its kind, its params and who gave it.
// What the platform does for a wake that waits names no actor.
func TestSleepAndWakeTimelineEntries(t *testing.T) {
	t.Run("sleep of the deployment", func(t *testing.T) {
		f := newWakeWaitFixture(t, true)
		wantOrder(t, f.h.sleepDeployment, f.newcomer.ID, "", "?level=2&mode=abort", 200, `{"status":"sleeping","level":2,"mode":"abort","wake_on_request":false}`)
		wantOrderTimeline(t, f.st, f.newcomer.ID, `lifecycle SLEEP_ORDERED {"actor":"carol","level":2,"mode":"abort","scope":"deployment","wake_on_request":false}`)
	})
	t.Run("sleep a request ends", func(t *testing.T) {
		f := newWakeWaitFixture(t, true)
		wantOrder(t, f.h.sleepDeployment, f.newcomer.ID, "", "?wake_on_request=true", 200, `{"status":"sleeping","level":1,"mode":"wait","wake_on_request":true}`)
		wantOrderTimeline(t, f.st, f.newcomer.ID, `lifecycle SLEEP_ORDERED {"actor":"carol","level":1,"mode":"wait","scope":"deployment","wake_on_request":true}`)
	})
	t.Run("sleep of a role", func(t *testing.T) {
		h, st, id := pdSleepFixture(t)
		wantOrder(t, h.sleepDeployment, id, "", "?role=decode", 400, `{"code":"SLEEP_ROLE_CANNOT_EMPTY","error":"the role cannot be left without an awake instance; sleep the whole deployment instead","params":{"role":"decode"}}`)
		wantOrderTimeline(t, st, id)
		wantOrder(t, h.sleepDeployment, id, "", "?role=prefill", 200, `{"status":"sleeping","level":1,"mode":"wait","role":"prefill","instances":["prefill-0","prefill-1"],"wake_on_request":false}`)
		wantOrderTimeline(t, st, id, `lifecycle SLEEP_ORDERED {"actor":"carol","instances":["prefill-0","prefill-1"],"level":1,"mode":"wait","role":"prefill","scope":"role","wake_on_request":false}`)
	})
	t.Run("sleep of a replica", func(t *testing.T) {
		f := newWakeWaitFixture(t, true)
		wantOrder(t, f.h.sleepInstance, 0, "newcomer-1", "", 200, sleepNewcomerAlone)
		wantOrderTimeline(t, f.st, f.newcomer.ID, `lifecycle SLEEP_ORDERED {"actor":"carol","instances":["newcomer-1"],"level":1,"mode":"wait","scope":"replica","wake_on_request":false}`)
	})
	for query, answer := range map[string]string{
		"":              `{"status":"waking"}`,
		"?partial=true": `{"status":"waking","woken":["alone-1"]}`,
		"?wait=true":    `{"status":"waking","woken":["alone-1"],"waiting":[],"yielded":[],"yielded_held":[]}`,
	} {
		t.Run("wake"+query, func(t *testing.T) {
			f, dep := aloneAsleep(t)
			wantOrder(t, f.h.wakeDeployment, dep.ID, "", query, 200, answer)
			wantOrderTimeline(t, f.st, dep.ID, `lifecycle WAKE_ORDERED {"actor":"carol","instances":["alone-1"]}`)
		})
		t.Run("wake of a replica"+query, func(t *testing.T) {
			want := answer
			if query != "?wait=true" { // a replica wakes whole: partial is not read
				want = `{"status":"waking","instances":["alone-1"]}`
			}
			f, dep := aloneAsleep(t)
			wantOrder(t, f.h.wakeInstance, 0, "alone-1", query, 200, want)
			wantOrderTimeline(t, f.st, dep.ID, `lifecycle WAKE_ORDERED {"actor":"carol","instances":["alone-1"]}`)
		})
	}
	t.Run("release", func(t *testing.T) {
		f := newWakeWaitFixture(t, true)
		wantOrder(t, f.h.releaseSleepHold, f.sleeper.ID, "", "", 200, `{"released":["sleeper-1"]}`)
		wantOrder(t, f.h.releaseSleepHold, f.sleeper.ID, "", "", 200, `{"released":[]}`)
		wantOrderTimeline(t, f.st, f.sleeper.ID, `lifecycle SLEEP_HOLD_RELEASED {"actor":"carol","instances":["sleeper-1"]}`)
	})
	t.Run("yielding wake", func(t *testing.T) {
		f := newWakeWaitFixture(t, true)
		wantOrder(t, f.h.wakeDeployment, f.sleeper.ID, "", "?yield=true", 202, sleeperYielded)
		wantOrderTimeline(t, f.st, f.sleeper.ID, `automation WAKE_WAITING {"instances":["sleeper-1"],"trigger":"operator","yielded":["newcomer"]}`)
		wantOrderTimeline(t, f.st, f.newcomer.ID, fmt.Sprintf(`automation YIELDED_FOR_WAKE {"deployment":"sleeper","for_deployment":%d,"instances":["newcomer-1"],"level":1,"wake_on_request":false}`, f.sleeper.ID))
		// The end of the wait has no entry.
		wantOrder(t, f.h.endWakeWaiting, f.sleeper.ID, "", "", 200, `{"items":["sleeper-1"],"total":1}`)
		if got := orderTimeline(t, f.st, f.sleeper.ID); len(got) != 1 {
			t.Fatalf("timeline = %q, want the wait alone", got)
		}
	})
}

// aloneAsleep is a deployment asleep at L1 with the card to itself.
func aloneAsleep(t *testing.T) (sleepFixture, *store.Deployment) {
	t.Helper()
	f := newSleepFixture(t)
	dep := f.deployment(t, &store.Deployment{Name: "alone", ServedName: "alone", Engine: "vllm", Sleepable: true, DesiredSleep: 1})
	f.instance(t, dep, "alone-1", 1)
	return f, dep
}

// The whole answer of the refusals that carry params, and that they write
// and record nothing.
func TestSleepAndWakeRefusalBodies(t *testing.T) {
	t.Run("not enabled", func(t *testing.T) {
		f := newSleepFixture(t)
		plain := f.deployment(t, &store.Deployment{Name: "plain", ServedName: "plain", Engine: "vllm"})
		f.instance(t, plain, "plain-1", 0)
		for _, handler := range []http.HandlerFunc{f.h.sleepDeployment, f.h.wakeDeployment, f.h.releaseSleepHold, f.h.sleepInstance, f.h.wakeInstance} {
			// Refused before the choice and the role are read.
			wantOrder(t, handler, plain.ID, "plain-1", "?wake_on_request=maybe&role=x", 400, sleepNotEnabled)
		}
		wantOrderTimeline(t, f.st, plain.ID)
	})
	t.Run("unsupported card", func(t *testing.T) {
		f := newWakeWaitFixture(t, true)
		setSleepFixtureGPUVendor(t, f.sleepFixture, f.node.GPUs[0].ID, "apple")
		answer := fmt.Sprintf(`{"code":"ACCELERATOR_FEATURE_UNSUPPORTED","error":"the selected accelerator does not support sleep mode","params":{"engine":"vllm","feature":"engine_sleep","vendor":%q}}`, accelerator.VendorBrand("apple"))
		wantOrder(t, f.h.sleepDeployment, f.newcomer.ID, "", "", 400, answer)
		wantOrder(t, f.h.sleepInstance, 0, "newcomer-1", "", 400, answer)
		f.wantUntouched(t)
	})
	t.Run("no room", func(t *testing.T) {
		f := newWakeWaitFixture(t, true)
		for _, handler := range []http.HandlerFunc{f.h.wakeDeployment, f.h.wakeInstance} {
			rec := httptest.NewRecorder()
			orderAs(carolOrders, handler, rec, f.sleeper.ID, "sleeper-1", "")
			need, free := shortfallOf(t, rec.Body.String())
			gib := fmt.Sprintf("%.1f", float64(need-free)/(1<<30))
			want := fmt.Sprintf(`{"code":"WAKE_INSUFFICIENT_GPU_MEMORY","error":"GPU [0] on node sleep-node cannot take the sleeping instance back: %[1]s GiB short; stop or sleep newcomer first",`+
				`"params":{"can_yield":true,"gpu_indexes":[0],"held_by":"occupants","node":"sleep-node","occupants":["newcomer"],`+
				`"refused":[{"instances":["sleeper-1"],"node":"sleep-node","gpu_indexes":[0],"shortfall_gib":"%[1]s","occupants":["newcomer"]}],`+
				`"shortfall_gib":"%[1]s","shortfalls":[{"free_bytes":%[3]d,"gpu_index":0,"held_outside":false,"need_bytes":%[2]d,"occupants":["newcomer"],"sleepers":null}],"sleepers":[]}}`, gib, need, free)
			if rec.Code != http.StatusConflict || strings.TrimSpace(rec.Body.String()) != want {
				t.Fatalf("%d %s\nwant 409 %s", rec.Code, rec.Body, want)
			}
		}
		f.wantUntouched(t)
	})
	t.Run("held outside", func(t *testing.T) {
		f := newWakeWaitFixture(t, true)
		f.holdOutside(t)
		for _, handler := range []http.HandlerFunc{f.h.wakeDeployment, f.h.wakeInstance} {
			rec := httptest.NewRecorder()
			orderAs(carolOrders, handler, rec, f.sleeper.ID, "sleeper-1", "")
			need, _ := shortfallOf(t, rec.Body.String())
			want := fmt.Sprintf(`{"code":"WAKE_GPU_HELD_OUTSIDE","error":"GPU [0] on node sleep-node is held by a process outside the platform; the sleeping instance stays asleep until it is gone",`+
				`"params":{"can_yield":false,"gpu_indexes":[0],"held_by":"unknown","node":"sleep-node","occupants":[],`+
				`"refused":[{"instances":["sleeper-1"],"node":"sleep-node","gpu_indexes":[0],"shortfall_gib":"0.0","occupants":[],"held_outside":true}],`+
				`"shortfall_gib":"0.0","shortfalls":[{"free_bytes":0,"gpu_index":0,"held_outside":true,"need_bytes":%d,"occupants":null,"sleepers":null}],"sleepers":[]}}`, need)
			if rec.Code != http.StatusConflict || strings.TrimSpace(rec.Body.String()) != want {
				t.Fatalf("%d %s\nwant 409 %s", rec.Code, rec.Body, want)
			}
		}
		f.wantUntouched(t)
	})
	t.Run("yield blocked", func(t *testing.T) {
		f := newWakeWaitFixture(t, false)
		wantOrder(t, f.h.wakeDeployment, f.sleeper.ID, "", "?yield=true", 409,
			`{"code":"WAKE_YIELD_BLOCKED","error":"cannot make room: newcomer cannot be put to sleep","params":{"occupants":["newcomer"],"woken":[]}}`)
		f.wantUntouched(t)
	})
	t.Run("yield blocked by another tenant", func(t *testing.T) {
		f := newTenantWakeWaitFixture(t, false)
		wantOrder(t, f.h.wakeInstance, 0, "sleeper-1", "?yield=true", 409,
			`{"code":"WAKE_YIELD_BLOCKED","error":"cannot make room:  cannot be put to sleep (and 1 deployments of other tenants)","params":{"occupants":[],"other_tenants":1,"woken":[]}}`)
		f.wantUntouched(t)
	})
}

// shortfallOf is the bytes the first shortfall of a refused wake needs and
// has free: they follow from the ledger's estimates, not from the answer.
func shortfallOf(t *testing.T, body string) (need, free int64) {
	t.Helper()
	var refused struct {
		Params struct {
			Shortfalls []struct {
				Need int64 `json:"need_bytes"`
				Free int64 `json:"free_bytes"`
			} `json:"shortfalls"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(body), &refused); err != nil || len(refused.Params.Shortfalls) != 1 {
		t.Fatalf("%s has not one shortfall (%v)", body, err)
	}
	return refused.Params.Shortfalls[0].Need, refused.Params.Shortfalls[0].Free
}

// A disabled tenant's sleeper that would fit is not woken by a wake that
// waits either, nor by one of its replica alone.
func TestADisabledTenantsWaitingAndReplicaWakesAreRefused(t *testing.T) {
	f := newSleepFixture(t)
	if err := f.st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	dora, _, err := f.st.InTenant(2).CreateExternalUser("dora", "acme", "corp:9")
	if err != nil {
		t.Fatal(err)
	}
	dep := f.deployment(t, &store.Deployment{TenantID: 2, OwnerAccountID: dora.ID, Name: "dozer", ServedName: "dozer", Engine: "vllm", Sleepable: true, DesiredSleep: 1})
	f.instance(t, dep, "dozer-1", 1)
	if _, err := f.st.DisableTenant(context.Background(), 2, store.LockReasonAdmin); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		handler http.HandlerFunc
		query   string
	}{
		{f.h.wakeDeployment, "?partial=true"}, {f.h.wakeDeployment, "?wait=true"}, {f.h.wakeDeployment, "?yield=true"},
		{f.h.wakeInstance, ""}, {f.h.wakeInstance, "?wait=true"},
	} {
		rec := httptest.NewRecorder()
		orderAs(auth.Claims{UserID: dora.ID, Username: "dora", Role: "user", TenantID: 2}, tc.handler, rec, dep.ID, "dozer-1", tc.query)
		if rec.Code != http.StatusConflict || strings.TrimSpace(rec.Body.String()) != tenantDisabledJSON {
			t.Fatalf("wake%s = %d %s, want 409 %s", tc.query, rec.Code, rec.Body, tenantDisabledJSON)
		}
	}
	if inst, err := f.st.InstanceByUUID("dozer-1"); err != nil || inst.SleepIntent() != 1 || inst.WakeWaitingSince != nil {
		t.Fatalf("the replica = %+v %v, want it still asleep and not waiting", inst, err)
	}
	wantOrderTimeline(t, f.st, dep.ID)
}
