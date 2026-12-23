package api

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	nodeUnknown       = `{"code":"NOT_FOUND","error":"not found"}`
	nodeUnreadable    = `{"code":"NOT_FOUND","error":"injected read failure"}`
	nodeRowsFailed    = `{"code":"INTERNAL_ERROR","error":"injected read failure"}`
	evictSchedulable  = `{"code":"NODE_SCHEDULABLE","error":"cordon or drain the node before evicting its replicas"}`
	evictedNothing    = `{"evicted":[]}`
	evictedEverything = `{"evicted":["multi-leader","pinned-1","pool-1"]}`
)

// nodeEvictionRig is schedulingFixture's two nodes and three deployments.
type nodeEvictionRig struct {
	t    *testing.T
	h    *apiHandlers
	st   *store.Store
	deps map[string]*store.Deployment
}

func newNodeEvictionRig(t *testing.T, scheduling store.NodeScheduling) *nodeEvictionRig {
	t.Helper()
	h, st, deps := schedulingFixture(t)
	if scheduling != store.NodeSchedulable {
		if _, err := st.SetNodeScheduling("drain-a", scheduling); err != nil {
			t.Fatal(err)
		}
	}
	return &nodeEvictionRig{t: t, h: h, st: st, deps: deps}
}

func (r *nodeEvictionRig) wantEvict(uuid string, status int, answer string) {
	r.t.Helper()
	if got, body := callNode(r.t, r.h.evictNode, http.MethodPost, uuid, "/evict", ""); got != status || strings.TrimSpace(body) != answer {
		r.t.Fatalf("evict %s = %d %s, want %d %s", uuid, got, body, status, answer)
	}
}

func (r *nodeEvictionRig) state(uuid string) string {
	r.t.Helper()
	inst, err := r.st.InstanceByUUID(uuid)
	if err != nil {
		r.t.Fatal(err)
	}
	return inst.State
}

// evictions are the evictions on a deployment's timeline by the instance
// each names, with the params the eviction gave; what the store adds to say
// where the instance ran is left out.
func (r *nodeEvictionRig) evictions(name string) map[string]map[string]any {
	r.t.Helper()
	dep := r.deps[name]
	events, err := r.st.InTenant(dep.TenantID).DeploymentTimeline(dep.ID, 0, 50)
	if err != nil {
		r.t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for _, event := range events {
		if event.Code != store.EventReplicaRestarted {
			continue
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(event.Data), &data); err != nil || event.Kind != store.EventKindSchedule {
			r.t.Fatalf("event of %s = %+v (%v), want a schedule entry", name, event, err)
		}
		given := map[string]any{}
		for _, key := range []string{"instance", "drain", "evicted_from", "actor"} {
			if value, ok := data[key]; ok {
				given[key] = value
			}
		}
		instance, _ := data["instance"].(string)
		if out[instance] != nil {
			r.t.Fatalf("the eviction of %s is recorded twice", instance)
		}
		out[instance] = given
	}
	return out
}

func (r *nodeEvictionRig) wantUntouched() {
	r.t.Helper()
	for _, uuid := range []string{"pool-1", "pinned-1", "multi-leader", "multi-follower"} {
		if got := r.state(uuid); got != proto.InstRunning {
			r.t.Errorf("%s is %s, want it still running", uuid, got)
		}
	}
	for name := range r.deps {
		if got := r.evictions(name); len(got) != 0 {
			r.t.Errorf("%s has evictions recorded: %v", name, got)
		}
	}
}

// failInstanceUpdate fails the nth write of an instance row, every one when
// nth is 0, with err. It counts from when it is called.
func (r *nodeEvictionRig) failInstanceUpdate(nth int, err error) {
	r.t.Helper()
	const name = "test:node_evict_write"
	seen := 0
	if regErr := r.st.DB().Callback().Update().Before("gorm:update").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table != "instances" {
			return
		}
		if seen++; nth == 0 || seen == nth {
			_ = tx.AddError(err)
		}
	}); regErr != nil {
		r.t.Fatal(regErr)
	}
	r.t.Cleanup(func() { _ = r.st.DB().Callback().Update().Remove(name) })
}

// A refused eviction is refused for the node first, then for its scheduling,
// then for what cannot be read of it, and drains and records nothing.
func TestNodeEvictionRefusals(t *testing.T) {
	r := newNodeEvictionRig(t, store.NodeSchedulable)
	var nodesFail, instancesFail bool
	failReads(t, r.st, "nodes", &nodesFail)
	failReads(t, r.st, "instances", &instancesFail)

	r.wantEvict("missing", http.StatusNotFound, nodeUnknown)
	nodesFail, instancesFail = true, true
	r.wantEvict("drain-a", http.StatusNotFound, nodeUnreadable)
	nodesFail = false
	r.wantEvict("drain-a", http.StatusConflict, evictSchedulable)
	instancesFail = false
	r.wantEvict("drain-a", http.StatusConflict, evictSchedulable)
	if _, err := r.st.SetNodeScheduling("drain-a", store.NodeCordoned); err != nil {
		t.Fatal(err)
	}
	instancesFail = true
	r.wantEvict("drain-a", http.StatusInternalServerError, nodeRowsFailed)
	instancesFail = false
	r.wantUntouched()
}

// A draining node is evicted as a cordoned one is. Each leader is recorded
// on its own deployment's timeline, the multi-node replica's by its leader
// on the other node, naming the user when the request does.
func TestNodeEvictionIsRecorded(t *testing.T) {
	for name, actor := range map[string]string{"by a user": "carol", "by nobody named": ""} {
		t.Run(name, func(t *testing.T) {
			r := newNodeEvictionRig(t, store.NodeDraining)
			status, body := callNode(t, func(w http.ResponseWriter, req *http.Request) {
				if actor != "" {
					req = as(req, auth.Claims{UserID: 1, Username: actor, Role: auth.RoleAdmin, TenantID: uint(store.DefaultTenantID)})
				}
				r.h.evictNode(w, req)
			}, http.MethodPost, "drain-a", "/evict", "")
			if status != http.StatusAccepted || strings.TrimSpace(body) != evictedEverything {
				t.Fatalf("evict = %d %s", status, body)
			}
			for deployment, leader := range map[string]string{"pool": "pool-1", "pinned": "pinned-1", "multi": "multi-leader"} {
				want := map[string]any{"instance": leader, "drain": true, "evicted_from": "drain-a"}
				if actor != "" {
					want["actor"] = actor
				}
				if got := r.evictions(deployment); len(got) != 1 || !maps.Equal(got[leader], want) {
					t.Errorf("evictions of %s = %v, want %v", deployment, got, want)
				}
			}
		})
	}
}

// Only what fills a replica of an active deployment is evicted: a stopped
// deployment's instance and one already draining are left as they are, and
// so is a deployment that cannot be read.
func TestNodeEvictionLeavesWhatFillsNoReplica(t *testing.T) {
	r := newNodeEvictionRig(t, store.NodeCordoned)
	unreadable := true
	failReads(t, r.st, "deployments", &unreadable)
	r.wantEvict("drain-a", http.StatusAccepted, evictedNothing)
	unreadable = false
	r.wantUntouched()

	if err := r.st.SetDeploymentState(r.deps["pinned"].ID, store.DeployStopped); err != nil {
		t.Fatal(err)
	}
	if err := r.st.TransitionInstances(r.deps["pool"].ID, []string{"pool-1"}, []string{proto.InstRunning}, proto.InstDraining, "leaving"); err != nil {
		t.Fatal(err)
	}
	r.wantEvict("drain-a", http.StatusAccepted, `{"evicted":["multi-leader"]}`)
	if got := r.state("pinned-1"); got != proto.InstRunning {
		t.Errorf("the stopped deployment's instance is %s", got)
	}
	if inst, err := r.st.InstanceByUUID("pool-1"); err != nil || inst.Message != "leaving" {
		t.Errorf("the instance already draining was written again: %+v (%v)", inst, err)
	}
	for _, name := range []string{"pinned", "pool"} {
		if got := r.evictions(name); len(got) != 0 {
			t.Errorf("evictions of %s = %v", name, got)
		}
	}
}

// An instance that moved on since it was read is passed over without a word;
// the others are still evicted.
func TestNodeEvictionPassesOverALostRace(t *testing.T) {
	t.Run("every one", func(t *testing.T) {
		r := newNodeEvictionRig(t, store.NodeCordoned)
		r.failInstanceUpdate(0, store.ErrStateChanged)
		r.wantEvict("drain-a", http.StatusAccepted, evictedNothing)
		r.wantUntouched()
	})
	t.Run("one", func(t *testing.T) {
		r := newNodeEvictionRig(t, store.NodeCordoned)
		r.failInstanceUpdate(1, store.ErrStateChanged)
		status, body := callNode(t, r.h.evictNode, http.MethodPost, "drain-a", "/evict", "")
		var out struct {
			Evicted []string `json:"evicted"`
		}
		if err := json.Unmarshal([]byte(body), &out); err != nil || status != http.StatusAccepted || len(out.Evicted) != 2 {
			t.Fatalf("evict = %d %s (%v), want two of the three", status, body, err)
		}
		for _, uuid := range out.Evicted {
			if got := r.state(uuid); got != proto.InstDraining {
				t.Errorf("%s was answered evicted and is %s", uuid, got)
			}
		}
		r.wantRecordedAsDrained(2)
	})
}

// Each leader is its own write: one that fails ends the eviction with the
// server's error, and the replica evicted before it stays evicted and
// recorded.
func TestNodeEvictionKeepsWhatItDidBeforeAFailure(t *testing.T) {
	r := newNodeEvictionRig(t, store.NodeCordoned)
	r.failInstanceUpdate(2, errors.New("injected write failure"))
	r.wantEvict("drain-a", http.StatusInternalServerError, `{"code":"INTERNAL_ERROR","error":"injected write failure"}`)
	r.wantRecordedAsDrained(1)
}

// wantRecordedAsDrained checks that n leaders are draining and that exactly
// those have their eviction recorded.
func (r *nodeEvictionRig) wantRecordedAsDrained(n int) {
	r.t.Helper()
	drained := 0
	for name, leader := range map[string]string{"pool": "pool-1", "pinned": "pinned-1", "multi": "multi-leader"} {
		draining := r.state(leader) == proto.InstDraining
		if draining {
			drained++
		}
		if recorded := r.evictions(name)[leader] != nil; recorded != draining {
			r.t.Errorf("%s: draining %v, recorded %v", leader, draining, recorded)
		}
	}
	if drained != n {
		r.t.Errorf("%d leaders are draining, want %d", drained, n)
	}
}

// An eviction is asked for by the path alone: a body is not read.
func TestNodeEvictionTakesNoBody(t *testing.T) {
	r := newNodeEvictionRig(t, store.NodeCordoned)
	router := chi.NewRouter()
	router.Post("/nodes/{uuid}/evict", r.h.evictNode)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/nodes/drain-a/evict", strings.NewReader("not json")))
	if rec.Code != http.StatusAccepted || strings.TrimSpace(rec.Body.String()) != evictedEverything {
		t.Fatalf("evict = %d %s", rec.Code, rec.Body)
	}
}
