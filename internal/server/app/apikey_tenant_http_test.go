package app_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// Run with the tag the tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestAKeyATenantMakesCallsOnlyItsTenantsModels' ./internal/server/app/

// A member of a second tenant signs in, makes an API key in the console and
// calls the gateway with it: the key lists its tenant's models and not the
// default tenant's, does not find the default tenant's model by name, and
// the keys page's usage counts the tenant's keys alone, for either tenant.
func TestAKeyATenantMakesCallsOnlyItsTenantsModels(t *testing.T) {
	env := testenv.New(t)
	st := env.Store()
	if err := st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	second := st.InTenant(2)
	erin, err := second.CreateLocalUser("erin", "Erin", testenv.AdminPassword)
	if err != nil {
		t.Fatal(err)
	}
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "acme/chat", Revision: "main", Name: "chat",
		Operations: `[{"type":"openai.chat","endpoint":"/v1/chat/completions"}]`})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InTenant(store.DefaultTenantID).CreateDeploymentWithRequirements(&store.Deployment{Name: "mine", ServedName: "mine", ModelID: model.ID, OwnerAccountID: 1, State: store.DeployActive}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := second.CreateDeploymentWithRequirements(&store.Deployment{Name: "theirs", ServedName: "theirs", ModelID: model.ID, OwnerAccountID: erin.ID, State: store.DeployActive}, nil); err != nil {
		t.Fatal(err)
	}
	platform := env.API(t)
	member := tenantLogin(t, platform, "second", "erin")

	usage := map[rollup.UsageKey]rollup.Usage{}
	clients := map[store.TenantID]*testenv.APIClient{}
	prefixes := map[store.TenantID]string{}
	for tenant, console := range map[store.TenantID]*testenv.APIClient{store.DefaultTenantID: platform, 2: member} {
		code, raw := tenantCall(t, console, http.MethodPost, "/api/v1/apikeys", map[string]any{"name": "app"})
		var created struct {
			Key string `json:"key"`
		}
		if code != http.StatusCreated || json.Unmarshal(raw, &created) != nil || created.Key == "" {
			t.Fatalf("tenant %d creates a key = %d %s", tenant, code, raw)
		}
		identity, err := st.ResolveAPIKey(created.Key)
		if err != nil || store.TenantID(identity.TenantID) != tenant {
			t.Fatalf("tenant %d's key resolves to %+v (%v)", tenant, identity, err)
		}
		client := *platform
		client.Token = created.Key
		clients[tenant], prefixes[tenant] = &client, auth.PrefixOf(created.Key)
		usage[rollup.UsageKey{HourMS: time.Now().Truncate(time.Hour).UnixMilli(), TenantID: uint(tenant), APIKeyID: identity.KeyID, UserID: identity.UserID, DeploymentID: 1, Source: uxrecord.SourceAPI}] =
			rollup.Usage{Requests: int64(tenant) * 10}
	}

	// The route table follows the deployments a moment after they are made.
	for tenant, want := range map[store.TenantID]string{store.DefaultTenantID: "mine", 2: "theirs"} {
		env.Eventually(t, 10*time.Second, func() bool {
			code, raw := ownershipGet(t, clients[tenant], "/v1/models")
			var list struct {
				Data []struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			return code == http.StatusOK && json.Unmarshal(raw, &list) == nil && len(list.Data) == 1 && list.Data[0].ID == want
		})
	}
	resp, err := clients[2].PostJSON("/v1/chat/completions", []byte(`{"model":"mine","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || !bytes.Contains(raw, []byte("MODEL_NOT_FOUND")) {
		t.Errorf("tenant 2's key asks for the default tenant's model = %d %s, want 404 MODEL_NOT_FOUND", resp.StatusCode, raw)
	}

	if err := st.AddUsage(t.Context(), usage); err != nil {
		t.Fatal(err)
	}
	for tenant, console := range map[store.TenantID]*testenv.APIClient{store.DefaultTenantID: platform, 2: member} {
		code, raw := ownershipGet(t, console, "/api/v1/analytics/key-usage")
		var list struct {
			Items []struct {
				Prefix string `json:"prefix"`
				Week   struct {
					Requests int64 `json:"requests"`
				} `json:"last_7_days"`
			} `json:"items"`
		}
		if code != http.StatusOK || json.Unmarshal(raw, &list) != nil || len(list.Items) != 1 || list.Items[0].Prefix != prefixes[tenant] || list.Items[0].Week.Requests < int64(tenant)*10 {
			t.Errorf("tenant %d's key usage = %d %s, want its one key %s", tenant, code, raw, prefixes[tenant])
		}
	}
}
