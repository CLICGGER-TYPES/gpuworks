package app_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// Run with the tag the tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestATenantAdministratorDeploysWithTheSchedulersPlacement' ./internal/server/app/

// tenantCall sends method path with a JSON body as client and answers the
// status and the body.
func tenantCall(t *testing.T, client *testenv.APIClient, method, path string, body any) (int, []byte) {
	t.Helper()
	var resp *http.Response
	var err error
	if method == http.MethodGet {
		resp, err = client.Get(path)
	} else {
		raw, _ := json.Marshal(body)
		resp, err = client.PostJSON(path, raw)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

// An administrator of a second tenant deploys a registered model the way
// the console's automatic placement does, picking no node: it reads the
// model catalog, asks evaluate for the placement, creates the deployment
// with the node and cards evaluate chose, and the deployment is scheduled
// and runs, in its tenant and owned by it. This is the path the tenant
// allowlist opens for deploying (deployments.create, models.read); picking
// a node by hand is not part of it.
func TestATenantAdministratorDeploysWithTheSchedulersPlacement(t *testing.T) {
	env := testenv.NewWithPrivateHTTPHosts(t, "127.0.0.1")
	env.AddNode("fleet-node", testenv.WithGPUs(1, testenv.GPUSpec{Model: "A100", VRAMMB: 24576}), testenv.WithDriverName("docker"))
	env.WaitNodeOnline(t, "fleet-node")
	st := env.Store()
	nodes, err := st.ListNodes()
	if err != nil || len(nodes) != 1 {
		t.Fatalf("fixture nodes=%d err=%v", len(nodes), err)
	}
	model, err := st.UpsertModel(&store.Model{
		Source: "huggingface", SourceID: "acme/qwen3-4b-fake", Revision: "main", Name: "tenant-model", Arch: "qwen3", WeightBytes: 1 << 30,
		Meta: `{"model_type":"qwen3","num_hidden_layers":1,"hidden_size":256,"num_attention_heads":8,"num_key_value_heads":8,"max_position_embeddings":2048}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: nodes[0].ID, State: proto.MFPresent, Path: testenv.ModelDir(t, "fake")}); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	second := st.InTenant(2)
	dora, err := second.CreateLocalUser("dora", "Dora", testenv.AdminPassword)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.GrantAdmin(dora.ID); err != nil {
		t.Fatal(err)
	}
	platform := env.API(t)
	platform.Client.Timeout = 8 * time.Second
	admin2 := tenantLogin(t, platform, "second", "dora")

	// The deploy form offers the registered models.
	code, raw := tenantCall(t, admin2, http.MethodGet, "/api/v1/models", nil)
	var listed struct {
		Items []struct {
			ID uint `json:"id"`
		} `json:"items"`
	}
	if code != http.StatusOK || json.Unmarshal(raw, &listed) != nil || len(listed.Items) != 1 || listed.Items[0].ID != model.ID {
		t.Fatalf("tenant 2's model list = %d %s", code, raw)
	}
	// Automatic placement states no node: evaluate's answer is the node and
	// the cards.
	draft := map[string]any{"model_id": model.ID, "served_name": "tenant-model", "quick_params": map[string]any{"max_model_len": 512}}
	code, raw = tenantCall(t, admin2, http.MethodPost, "/api/v1/evaluate", draft)
	var evaluated struct {
		OK           bool   `json:"ok"`
		Image        string `json:"image"`
		SelectedNode *struct {
			UUID string `json:"uuid"`
		} `json:"selected_node"`
		Plan struct {
			Plan *struct {
				GPUs []int `json:"gpus"`
				TP   int   `json:"tp"`
			} `json:"plan"`
		} `json:"plan"`
	}
	if code != http.StatusOK || json.Unmarshal(raw, &evaluated) != nil || !evaluated.OK || evaluated.SelectedNode == nil || evaluated.Plan.Plan == nil {
		t.Fatalf("tenant 2's evaluate = %d %s", code, raw)
	}
	body := map[string]any{
		"name": "tenant-model", "model_id": model.ID, "served_name": "tenant-model", "quick_params": map[string]any{"max_model_len": 512},
		"placement_mode": "auto", "node_uuid": evaluated.SelectedNode.UUID, "image": evaluated.Image,
		"placement": map[string]any{"gpus": evaluated.Plan.Plan.GPUs, "tp": evaluated.Plan.Plan.TP},
	}
	code, raw = tenantCall(t, admin2, http.MethodPost, "/api/v1/deployments", body)
	var dep struct {
		ID uint `json:"id"`
	}
	if code != http.StatusCreated || json.Unmarshal(raw, &dep) != nil || dep.ID == 0 {
		t.Fatalf("tenant 2's create = %d %s", code, raw)
	}
	row, err := second.Deployment(dep.ID)
	if err != nil || row.OwnerAccountID != dora.ID {
		t.Fatalf("the deployment in tenant 2 = %+v (%v), want owned by %d", row, err, dora.ID)
	}
	if _, err := st.InTenant(store.DefaultTenantID).Deployment(dep.ID); err == nil {
		t.Fatal("tenant 2's deployment is in the default tenant")
	}
	env.Eventually(t, 25*time.Second, func() bool {
		instances, _ := second.InstancesForDeployment(dep.ID)
		for _, in := range instances {
			if in.State == proto.InstRunning {
				return true
			}
		}
		return false
	})
	// The tenant's console reads it running.
	if code, raw := tenantCall(t, admin2, http.MethodGet, "/api/v1/deployments/"+strconv.FormatUint(uint64(dep.ID), 10), nil); code != http.StatusOK {
		t.Fatalf("tenant 2 reads its deployment = %d %s", code, raw)
	}
}
