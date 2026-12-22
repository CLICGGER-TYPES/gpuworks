package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func (r *nodeEvictionRig) wantReplicas(uuid string, status int, answer string) {
	r.t.Helper()
	if got, body := callNode(r.t, r.h.nodeReplicas, http.MethodGet, uuid, "/replicas", ""); got != status || strings.TrimSpace(body) != answer {
		r.t.Fatalf("replicas of %s = %d %s\nwant %d %s", uuid, got, body, status, answer)
	}
}

// item is one replica on the wire; more is what follows its kind.
func (r *nodeEvictionRig) item(instance, deployment, state, kind, more string) string {
	return fmt.Sprintf(`{"instance":%q,"deployment_id":%d,"deployment":%q,"state":%q,"kind":%q%s}`, instance, r.deps[deployment].ID, deployment, state, kind, more)
}

// refused records why the scheduler placed no replica of a deployment.
func (r *nodeEvictionRig) refused(name string) *store.InstanceEvent {
	r.t.Helper()
	dep := r.deps[name]
	r.st.AddDeploymentEventCode(dep.TenantID, dep.ID, store.EventKindSchedule, store.EventDeploymentUnschedulable,
		map[string]any{"scheduler": map[string]any{"code": "no_free_gpu", "params": map[string]any{"node": "drain-b"}}})
	event, found, err := r.st.LatestScheduleEvent(dep.ID)
	if err != nil || !found {
		r.t.Fatalf("schedule event of %s: found %v, %v", name, found, err)
	}
	return &event
}

// The whole answer of a node being drained while its agent is away: the
// scheduler's refusal and the failed replacement are on the replica that
// waits for one, not on the pinned one, which no drain moves, nor on one of
// the same deployment that is already leaving. The failed attempt is told by
// its message.
func TestNodeReplicasOfADrainingNode(t *testing.T) {
	r := newNodeEvictionRig(t, store.NodeDraining)
	r.h.d.Online = func(string) bool { return false }
	a, err := r.st.NodeByUUID("drain-a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.st.NodeByUUID("drain-b")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []store.Instance{
		{UUID: "pool-leaving", NodeID: a.ID, State: proto.InstDraining},
		{UUID: "pool-failed", NodeID: a.ID, State: proto.InstFailed, Message: "out of memory"},
		{UUID: "pool-replacement", NodeID: b.ID, State: proto.InstStarting},
	} {
		row.DeploymentID = r.deps["pool"].ID
		if _, err := r.st.CreateInstance(&row); err != nil {
			t.Fatal(err)
		}
	}
	exit := 2
	if err := r.st.SetInstanceFailed("pool-replacement", proto.RuntimeFailure{Code: proto.ErrorContainerExited, ExitCode: &exit}, "container exited (code 2)"); err != nil {
		t.Fatal(err)
	}
	r.refused("pinned")
	at, err := json.Marshal(r.refused("pool").CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	feedback := `,"drain_reason":{"code":"no_free_gpu","params":{"node":"drain-b"}},"drain_reason_at":` + string(at) + `,"drain_message":"container exited (code 2)"`
	r.wantReplicas("drain-a", http.StatusOK, `{"drain_offline":true,"scheduling":"draining","items":[`+strings.Join([]string{
		r.item("pool-1", "pool", "running", "pool", feedback),
		r.item("pinned-1", "pinned", "running", "pinned", ""),
		r.item("multi-follower", "multi", "running", "named", ""),
		r.item("pool-leaving", "pool", "draining", "pool", ""),
	}, ",")+`]}`)

	// Cordoned, nothing is being moved: neither the feedback nor the agent
	// that is away is told.
	if _, err := r.st.SetNodeScheduling("drain-a", store.NodeCordoned); err != nil {
		t.Fatal(err)
	}
	r.wantReplicas("drain-a", http.StatusOK, `{"scheduling":"cordoned","items":[`+strings.Join([]string{
		r.item("pool-1", "pool", "running", "pool", ""),
		r.item("pinned-1", "pinned", "running", "pinned", ""),
		r.item("multi-follower", "multi", "running", "named", ""),
		r.item("pool-leaving", "pool", "draining", "pool", ""),
	}, ",")+`]}`)
}

// A refusal older than the instance on the node was about another placement:
// it is not this drain's.
func TestNodeReplicasLeaveOutAnOlderRefusal(t *testing.T) {
	r := newNodeEvictionRig(t, store.NodeDraining)
	event := r.refused("pool")
	if err := r.st.DB().Model(&store.Instance{}).Where(&store.Instance{UUID: "pool-1"}).
		Updates(store.Instance{CreatedAt: event.CreatedAt.Add(time.Minute)}).Error; err != nil {
		t.Fatal(err)
	}
	r.wantReplicas("drain-a", http.StatusOK, `{"scheduling":"draining","items":[`+strings.Join([]string{
		r.item("pool-1", "pool", "running", "pool", ""),
		r.item("pinned-1", "pinned", "running", "pinned", ""),
		r.item("multi-follower", "multi", "running", "named", ""),
	}, ",")+`]}`)
}

// A node that cannot be read is not found. What is on it, what a deployment
// requires and what its scheduling said are the server's failures; a
// deployment that cannot be read is left out as one deleted meanwhile is.
func TestNodeReplicasWhenAReadFails(t *testing.T) {
	r := newNodeEvictionRig(t, store.NodeDraining)
	r.wantReplicas("missing", http.StatusNotFound, nodeUnknown)
	for _, tc := range []struct {
		table  string
		status int
		answer string
	}{
		{"nodes", http.StatusNotFound, nodeUnreadable},
		{"instances", http.StatusInternalServerError, nodeRowsFailed},
		{"deployments", http.StatusOK, `{"scheduling":"draining","items":[]}`},
		{"deployment_node_requirements", http.StatusInternalServerError, nodeRowsFailed},
		{"instance_events", http.StatusInternalServerError, nodeRowsFailed},
	} {
		failing := true
		failReads(t, r.st, tc.table, &failing)
		r.wantReplicas("drain-a", tc.status, tc.answer)
		failing = false
	}
}
