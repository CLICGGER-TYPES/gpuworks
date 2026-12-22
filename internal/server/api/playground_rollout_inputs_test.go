package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/proxy"
	"gpuworks.ai/gpuworks/internal/server/proxy/storeplane"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestPlaygroundCatalogInputsDuringRolloutDrain(t *testing.T) {
	h, st, _, _, carol := tenantFixture(t)
	node, err := st.RegisterNode("node", store.HashToken("token"), "node")
	if err != nil {
		t.Fatal(err)
	}
	gateway := proxy.New(nil, nil, nil, nil, 0)
	t.Cleanup(gateway.Close)
	h.d.Gateway.PlaygroundFilter = storeplane.PlaygroundFilter(gateway.PlaygroundFilter)
	add := func(name string, tenant store.TenantID, modelID uint, args []string) uint {
		t.Helper()
		// Historical deployments can share a served name in the same tenant.
		d := &store.Deployment{TenantID: tenant, ModelID: modelID, NodeID: node.ID,
			ServedName: "translation", Engine: "vllm", State: store.DeployActive}
		if tenant == store.DefaultTenantID {
			if err := st.DB().Create(d).Error; err != nil {
				t.Fatal(err)
			}
		} else {
			d.OwnerAccountID = carol.ID
			if _, err := createDeployment(st, d); err != nil {
				t.Fatal(err)
			}
		}
		state, err := json.Marshal(proto.InstanceDesiredState{ResolvedLaunch: proto.ResolvedLaunch{Argv: args}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.CreateInstance(&store.Instance{DeploymentID: d.ID, NodeID: node.ID, UUID: name, APIPort: 30000, State: proto.InstRunning, DesiredStateJSON: string(state)}); err != nil {
			t.Fatal(err)
		}
		return d.ID
	}
	check := func(claims auth.Claims, wantID uint, want ...string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.playgroundModels(rec, as(httptest.NewRequest(http.MethodGet, "/api/v1/playground/models", nil), claims))
		var catalog dto.PlaygroundCatalog
		if err := json.Unmarshal(rec.Body.Bytes(), &catalog); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("HTTP %d %s", rec.Code, rec.Body)
		}
		if wantID == 0 && len(catalog.Models) == 0 {
			return
		}
		if len(catalog.Models) != 1 || wantID == 0 {
			t.Fatalf("tenant %d, expected deployment %d, body %s", claims.TenantID, wantID, rec.Body)
		}
		got := catalog.Models[0]
		if got.DeploymentID != wantID || !slices.Equal(got.InputModalities, want) {
			t.Errorf("tenant %d, deployment %d inputs %v, want %d %v", claims.TenantID, got.DeploymentID, got.InputModalities, wantID, want)
		}
	}
	m, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "test/translation", Name: "translation", Revision: "main",
		Operations: `[{"type":"openai.chat"}]`, InputModalities: `["text","image"]`})
	if err != nil {
		t.Fatal(err)
	}
	admin := auth.Claims{UserID: 1, TenantID: uint(store.DefaultTenantID)}
	member := auth.Claims{UserID: carol.ID, TenantID: uint(carol.TenantID)}
	textOnly := []string{"--limit-mm-per-prompt", `{"image":0}`}
	older := add("optimized", store.DefaultTenantID, m.ID, textOnly)
	// A stale model reference does not prevent the remaining rollouts being listed.
	add("missing-model", store.DefaultTenantID, m.ID+1000, textOnly)
	newer := add("google", store.DefaultTenantID, m.ID, []string{"--limit-mm-per-prompt.image", "1"})
	other := add("other", carol.TenantID, m.ID, textOnly)
	check(admin, newer, "text")
	check(member, other, "text")
	gateway.SetDraining(newer, []string{"google"}, true)
	check(admin, older, "text")
	gateway.SetDraining(newer, []string{"google"}, false)
	gateway.SetDraining(older, []string{"optimized"}, true)
	check(admin, newer, "text", "image")
	gateway.SetDraining(newer, []string{"google"}, true)
	check(admin, 0)
	check(member, other, "text")
}
