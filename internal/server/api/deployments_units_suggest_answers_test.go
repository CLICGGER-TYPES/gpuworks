package api

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	suggestUnreadable = `{"code":"INTERNAL_ERROR","error":"injected read failure"}`
	suggestNotListed  = `{"code":"REPLICAS_BODY_SHAPE","error":"only a multi-node deployment's replicas are listed as units","params":{"want":"replicas"}}`
	suggestMalformed  = `{"code":"INTERNAL_ERROR","error":"decode placement: unexpected end of JSON input"}`
)

func wantSuggest(t *testing.T, h *apiHandlers, id uint, body string, status int, answer string) {
	t.Helper()
	got, text, _ := postSuggest(t, h, id, body)
	if got != status || strings.TrimSpace(text) != answer {
		t.Fatalf("suggest %q = %d %s, want %d %s", body, got, text, status, answer)
	}
}

// The deployment is looked up before the body is read, and one that cannot
// be read is a missing one, unlike the candidates'.
func TestSuggestUnitLooksTheDeploymentUpFirst(t *testing.T) {
	h, st, dep := suggestFixture(t)
	broken := false
	failReads(t, st, "deployments", &broken)
	for _, body := range []string{``, `{"x":`, listedReplica} {
		broken = false
		wantSuggest(t, h, dep.ID+100, body, http.StatusNotFound, `{"code":"NOT_FOUND","error":"not found"}`)
		broken = true
		wantSuggest(t, h, dep.ID, body, http.StatusNotFound, `{"code":"NOT_FOUND","error":"injected read failure"}`)
	}
	broken = false
	if status, body, _ := postSuggest(t, h, dep.ID, `{"x":`); status != http.StatusBadRequest {
		t.Fatalf("malformed body = %d %s, want 400", status, body)
	}
}

// Only a multi-node deployment that is not PD has its replicas suggested; a
// placement that cannot be read, or that states no tensor parallel degree,
// is a server failure.
func TestSuggestUnitShapeRefusals(t *testing.T) {
	pd, _, pdDep := createPDForOps(t)
	wantSuggest(t, pd, pdDep.ID, `{"units":[]}`, http.StatusBadRequest, suggestNotListed)

	h, st, dep := suggestFixture(t)
	for placement, answer := range map[string]string{
		`{"tp":`: suggestMalformed,
		`{"pd":`: suggestMalformed,
		`{}`:     `{"code":"INTERNAL_ERROR","error":"a multi-node deployment needs a tensor parallel degree"}`,
	} {
		setDeploymentColumn(t, st, dep.ID, "placement", placement)
		wantSuggest(t, h, dep.ID, listedReplica, http.StatusInternalServerError, answer)
	}
	setDeploymentColumn(t, st, dep.ID, "n_nodes", 1)
	setDeploymentColumn(t, st, dep.ID, "placement", `{"tp":1}`)
	wantSuggest(t, h, dep.ID, listedReplica, http.StatusBadRequest, suggestNotListed)
}

// Whatever a suggestion is decided from that cannot be read is a server
// failure, never "nothing fits".
func TestSuggestUnitStoreFailures(t *testing.T) {
	h, st, dep := suggestFixture(t)
	for _, table := range []string{"deployment_node_requirements", "nodes", "instances", "model_files", "networks", "image_versions", "models"} {
		t.Run(table, func(t *testing.T) {
			broken := true
			failReads(t, st, table, &broken)
			wantSuggest(t, h, dep.ID, listedReplica, http.StatusInternalServerError, suggestUnreadable)
		})
	}
}

// A node's agent is asked for through the hub, and without one the node's
// stored state answers.
func TestSuggestUnitCountsOfflineNodes(t *testing.T) {
	const want = `{"unit":null,"reason":{"code":"unit_none","params":{"busy":2,"cordoned":1,"largest":1,"no_network":0,"nodes":5,"offline":1,"per_rank":1,"ranks":2,"unmet":0}}}`
	h, st, dep := suggestFixture(t)
	h.d.Online = func(uuid string) bool { return uuid != "s-3" }
	wantSuggest(t, h, dep.ID, listedReplica, http.StatusOK, want)
	h.d.Online = nil
	if err := st.SetNodeState("s-3", store.NodeStateOffline); err != nil {
		t.Fatal(err)
	}
	wantSuggest(t, h, dep.ID, listedReplica, http.StatusOK, want)
}

// A suggestion writes nothing, neither when its ranks fit nor when the trial
// plan refuses one.
func TestSuggestUnitWritesNothing(t *testing.T) {
	h, st, dep := suggestFixture(t)
	if _, err := st.SetNodeScheduling("s-4", store.NodeSchedulable); err != nil {
		t.Fatal(err)
	}
	const name = "test:suggest_writes"
	writes := 0
	count := func(*gorm.DB) { writes++ }
	callbacks := st.DB().Callback()
	if err := errors.Join(
		callbacks.Create().Before("gorm:create").Register(name, count),
		callbacks.Update().Before("gorm:update").Register(name, count),
		callbacks.Delete().Before("gorm:delete").Register(name, count),
	); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = errors.Join(callbacks.Create().Remove(name), callbacks.Update().Remove(name), callbacks.Delete().Remove(name))
	})
	if status, body, got := postSuggest(t, h, dep.ID, listedReplica); status != http.StatusOK || got.Unit == nil || writes != 0 {
		t.Fatalf("suggest = %d %s after %d writes", status, body, writes)
	}
	if err := st.DB().Model(&store.Model{}).Where("id = ?", dep.ModelID).Update("weight_bytes", int64(400)<<30).Error; err != nil {
		t.Fatal(err)
	}
	if writes != 1 {
		t.Fatalf("the test's own write was counted %d times, want once", writes)
	}
	if status, body, got := postSuggest(t, h, dep.ID, listedReplica); status != http.StatusOK || got.Reason == nil || got.Reason.Code != "unit_no_fit" || writes != 1 {
		t.Fatalf("suggest = %d %s after %d writes", status, body, writes-1)
	}
}
