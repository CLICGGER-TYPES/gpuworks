package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	candidatesUnreadable = `{"code":"INTERNAL_ERROR","error":"injected read failure"}`
	candidatesNoLimit    = `{"code":"FIELD_INVALID","error":"limit must be between 1 and 200","params":{"detail":"1..200","field":"limit"}}`
	candidatesNoOffset   = `{"code":"FIELD_INVALID","error":"offset must not be negative","params":{"detail":"\u003e=0","field":"offset"}}`
	candidatesHead       = `{"nodes":5,"counts":{"busy":1,"cordoned":0,"offline":1,"room":1,"unmet":2},"unmet_by_key":{"gpuworks.ai/vendor":1,"pool":1},"placement_strategy":"spread",`
)

func wantCandidates(t *testing.T, h *apiHandlers, id uint, query string, status int, answer string) {
	t.Helper()
	got, body := getCandidates(t, h, id, query)
	if got != status || strings.TrimSpace(string(body)) != answer {
		t.Fatalf("candidates%s = %d %s, want %d %s", query, got, body, status, answer)
	}
}

// setDeploymentColumn writes one column of the deployment as it is given,
// past the checks of the store's own writes.
func setDeploymentColumn(t *testing.T, st *store.Store, id uint, column string, value any) {
	t.Helper()
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", id).Update(column, value).Error; err != nil {
		t.Fatal(err)
	}
}

// The deployment is looked up before the query is read: a missing one is a
// 404 and one that cannot be read a server failure, whatever the query says.
func TestCandidatesLookTheDeploymentUpFirst(t *testing.T) {
	h, st, dep := candidatesFixture(t)
	broken := false
	failReads(t, st, "deployments", &broken)
	for _, query := range []string{"", "?limit=0", "?status=nope"} {
		broken = false
		wantCandidates(t, h, dep.ID+100, query, http.StatusNotFound, `{"code":"NOT_FOUND","error":"not found"}`)
		broken = true
		wantCandidates(t, h, dep.ID, query, http.StatusInternalServerError, candidatesUnreadable)
	}
}

// A malformed query is refused before anything of the pool is read, its
// limit first, then its offset, then its status.
func TestCandidatesQueryRefusals(t *testing.T) {
	h, st, dep := candidatesFixture(t)
	broken := true
	failReads(t, st, "nodes", &broken)
	for query, answer := range map[string]string{
		"?limit=0":                       candidatesNoLimit,
		"?limit=201":                     candidatesNoLimit,
		"?limit=x&offset=-1&status=nope": candidatesNoLimit,
		"?offset=-1&status=nope":         candidatesNoOffset,
		"?offset=x":                      candidatesNoOffset,
		"?status=nope":                   `{"code":"FIELD_INVALID","error":"status must be room, busy, unmet, cordoned or offline","params":{"detail":"nope","field":"status"}}`,
	} {
		wantCandidates(t, h, dep.ID, query, http.StatusBadRequest, answer)
	}
}

// A page past the last entry is empty and still says how many there are,
// all of them or those of the status asked for.
func TestCandidatesPastTheLastPage(t *testing.T) {
	h, _, dep := candidatesFixture(t)
	wantCandidates(t, h, dep.ID, "?limit=1&offset=10", http.StatusOK, candidatesHead+`"total":5,"offset":10,"limit":1,"items":[]}`)
	wantCandidates(t, h, dep.ID, "?limit=200&offset=2&status=unmet", http.StatusOK, candidatesHead+`"total":2,"offset":2,"limit":200,"items":[]}`)
	wantCandidates(t, h, dep.ID, "?status=cordoned", http.StatusOK, candidatesHead+`"total":0,"offset":0,"limit":50,"items":[]}`)
}

// Without a hub a node is online when its stored state says so.
func TestCandidatesWithoutAHub(t *testing.T) {
	h, st, dep := candidatesFixture(t)
	h.d.Online = nil
	for _, uuid := range []string{"n-busy", "n-offline", "n-ascend", "n-plain"} {
		if err := st.SetNodeState(uuid, store.NodeStateOnline); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SetNodeState("n-room", store.NodeStateOffline); err != nil {
		t.Fatal(err)
	}
	wantCandidates(t, h, dep.ID, "?status=offline", http.StatusOK, candidatesHead+`"total":1,"offset":0,"limit":50,"items":[`+
		`{"uuid":"n-room","name":"n-room","status":"offline","replicas":0,"free_gpus":1,"gpus":1,"model":"present"}]}`)
	wantCandidates(t, h, dep.ID, "?status=room", http.StatusOK, candidatesHead+`"total":1,"offset":0,"limit":50,"items":[`+
		`{"uuid":"n-offline","name":"n-offline","status":"room","rank":1,"replicas":0,"free_gpus":1,"gpus":1,"model":"absent"}]}`)
}

// Whatever the pool is built from that cannot be read is a server failure.
// The model is read before the image's driver floor and is the one named
// when neither can be.
func TestCandidatesStoreFailures(t *testing.T) {
	h, st, dep := candidatesFixture(t)
	setDeploymentColumn(t, st, dep.ID, "image", "example/vllm:test")
	unreadableModel := fmt.Sprintf(`{"code":"INTERNAL_ERROR","error":"load deployment %d model record %d: injected read failure"}`, dep.ID, dep.ModelID)
	broken := map[string]*bool{}
	for _, table := range []string{"nodes", "instances", "model_files", "deployment_node_requirements", "models", "image_versions"} {
		broken[table] = new(bool)
		failReads(t, st, table, broken[table])
	}
	for _, tc := range []struct {
		tables []string
		answer string
	}{
		{[]string{"nodes"}, candidatesUnreadable},
		{[]string{"instances"}, candidatesUnreadable},
		{[]string{"model_files"}, candidatesUnreadable},
		{[]string{"deployment_node_requirements"}, candidatesUnreadable},
		{[]string{"image_versions"}, candidatesUnreadable},
		{[]string{"models"}, unreadableModel},
		{[]string{"models", "image_versions"}, unreadableModel},
	} {
		for _, table := range tc.tables {
			*broken[table] = true
		}
		wantCandidates(t, h, dep.ID, "", http.StatusInternalServerError, tc.answer)
		for _, table := range tc.tables {
			*broken[table] = false
		}
	}
	if status, body := getCandidates(t, h, dep.ID, ""); status != http.StatusOK {
		t.Fatalf("with every table readable = %d %s", status, body)
	}
	setDeploymentColumn(t, st, dep.ID, "placement", `{"tp":`)
	wantCandidates(t, h, dep.ID, "", http.StatusInternalServerError, `{"code":"INTERNAL_ERROR","error":"decode placement: unexpected end of JSON input"}`)
}
