package app_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// Run with the tag the tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestBatchAPIStaysInTheKeysTenant' ./internal/server/app/

// A batch over /v1 acts in its key's tenant (ADR 0099 decisions 4 and 6): a
// key of tenant 2 cannot send a batch to a served name only the default
// tenant has, and the batches and files of one tenant do not exist for a key
// of the other, nor for the console of the other tenant's administrator.
func TestBatchAPIStaysInTheKeysTenant(t *testing.T) {
	env := testenv.New(t)
	st := env.Store()
	if err := st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	second := st.InTenant(2)
	carol, _, err := second.CreateExternalUser("carol", "acme", "corp:9")
	if err != nil {
		t.Fatal(err)
	}
	// A batch's lines go only to deployments whose model declares the
	// endpoint; the two tenants' deployments share one chat model, as
	// every tenant reads the platform's catalog.
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "acme/chat", Revision: "main", Name: "chat",
		Operations: `[{"type":"openai.chat","endpoint":"/v1/chat/completions"}]`})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InTenant(store.DefaultTenantID).CreateDeploymentWithRequirements(&store.Deployment{Name: "mine", ServedName: "mine", ModelID: model.ID, OwnerAccountID: 1, State: store.DeployStopped}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := second.CreateDeploymentWithRequirements(&store.Deployment{Name: "theirs", ServedName: "theirs", ModelID: model.ID, OwnerAccountID: carol.ID, State: store.DeployStopped}, nil); err != nil {
		t.Fatal(err)
	}
	admin := env.API(t)
	mineKey, err := st.InTenant(store.DefaultTenantID).CreateAPIKey("mine", 1)
	if err != nil {
		t.Fatal(err)
	}
	theirKey, err := second.CreateAPIKey("theirs", carol.ID)
	if err != nil {
		t.Fatal(err)
	}
	mine := &testenv.APIClient{Client: admin.Client, BaseURL: admin.BaseURL, Token: mineKey}
	theirs := &testenv.APIClient{Client: admin.Client, BaseURL: admin.BaseURL, Token: theirKey}
	line := func(model string) string {
		return `{"custom_id":"a","method":"POST","url":"/v1/chat/completions","body":{"model":"` + model + `","messages":[]}}` + "\n"
	}
	create := func(client *testenv.APIClient, model string) (int, []byte) {
		t.Helper()
		var file struct {
			ID string `json:"id"`
		}
		if raw := ownershipUpload(t, client, "/v1/files", line(model)); json.Unmarshal(raw, &file) != nil || file.ID == "" {
			t.Fatalf("upload=%s", raw)
		}
		resp, err := client.PostJSON("/v1/batches", []byte(fmt.Sprintf(`{"input_file_id":%q,"endpoint":"/v1/chat/completions","completion_window":"24h"}`, file.ID)))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}
	// The default tenant's served name does not exist for tenant 2's key.
	if code, raw := create(theirs, "mine"); code != http.StatusBadRequest || !bytes.Contains(raw, []byte(`"model_not_found"`)) {
		t.Fatalf("tenant 2's batch to the default tenant's model = %d %s, want model_not_found", code, raw)
	}
	code, raw := create(theirs, "theirs")
	var b struct {
		ID          string `json:"id"`
		InputFileID string `json:"input_file_id"`
	}
	if code != http.StatusOK || json.Unmarshal(raw, &b) != nil || b.ID == "" {
		t.Fatalf("tenant 2's batch to its model = %d %s", code, raw)
	}
	for _, path := range []string{"/v1/batches/" + b.ID, "/v1/files/" + b.InputFileID, "/v1/files/" + b.InputFileID + "/content"} {
		if code, raw := ownershipGet(t, mine, path); code != http.StatusNotFound {
			t.Errorf("the default tenant's key GET %s = %d %s, want 404", path, code, raw)
		}
		if code, raw := ownershipGet(t, theirs, path); code != http.StatusOK {
			t.Errorf("tenant 2's key GET %s = %d %s, want 200", path, code, raw)
		}
	}
	for _, path := range []string{"/v1/batches", "/v1/files"} {
		if code, raw := ownershipGet(t, mine, path); code != http.StatusOK || bytes.Contains(raw, []byte(b.ID)) || bytes.Contains(raw, []byte(b.InputFileID)) {
			t.Errorf("the default tenant's key lists %s = %d %s", path, code, raw)
		}
	}
	resp, err := mine.PostJSON("/v1/batches/"+b.ID+"/cancel", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	cancelRaw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("the default tenant's key cancels tenant 2's batch = %d %s", resp.StatusCode, cancelRaw)
	}
	// The default tenant's administrator sees every batch of its tenant, and
	// none of tenant 2's.
	if code, raw := ownershipGet(t, admin, "/api/v1/batches"); code != http.StatusOK || bytes.Contains(raw, []byte(b.ID)) {
		t.Errorf("the default tenant's console lists = %d %s", code, raw)
	}
	if code, raw := ownershipGet(t, admin, "/api/v1/batches/"+b.ID); code != http.StatusNotFound {
		t.Errorf("the default tenant's console reads tenant 2's batch = %d %s", code, raw)
	}
}

// consoleUpload posts a batch input file to the console's POST
// /api/v1/batches as client, with the extra form fields, and answers the
// status and body.
func consoleUpload(t *testing.T, client *testenv.APIClient, contents string, fields map[string]string) (int, string) {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for name, value := range fields {
		if err := form.WriteField(name, value); err != nil {
			t.Fatal(err)
		}
	}
	part, err := form.CreateFormFile("file", "input.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, contents); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, "/api/v1/batches", &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(raw))
}

// tenantLogin signs in to tenant slug as username with the test password.
func tenantLogin(t *testing.T, base *testenv.APIClient, slug, username string) *testenv.APIClient {
	t.Helper()
	client := &testenv.APIClient{Client: base.Client, BaseURL: base.BaseURL}
	resp, err := client.PostJSON("/api/v1/auth/login", []byte(fmt.Sprintf(`{"tenant":%q,"username":%q,"password":%q}`, slug, username, testenv.AdminPassword)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Token string `json:"token"`
	}
	if raw, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &out) != nil || out.Token == "" {
		t.Fatalf("sign in to %s as %s = %d %s", slug, username, resp.StatusCode, raw)
	}
	client.Token = out.Token
	return client
}

// A batch the console uploads is created in the signed-in caller's tenant
// (ADR 0099 decisions 4 and 6): tenant 2's administrator signs in to its
// tenant, cannot send a batch to a served name only the default tenant has,
// creates one for its own, and the batch exists for its tenant's console
// and not for the default tenant's. Creating is an administrator's action,
// so tenant 2's member is refused for the level. The request priority
// classes are the platform's, so tenant 2's administrator may not name one,
// existing or not; its batch runs at the dictionary's class (batch).
func TestConsoleBatchCreateStaysInTheSessionsTenant(t *testing.T) {
	env := testenv.New(t)
	st := env.Store()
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
	if _, err := second.CreateLocalUser("erin", "Erin", testenv.AdminPassword); err != nil {
		t.Fatal(err)
	}
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "acme/chat", Revision: "main", Name: "chat",
		Operations: `[{"type":"openai.chat","endpoint":"/v1/chat/completions"}]`})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InTenant(store.DefaultTenantID).CreateDeploymentWithRequirements(&store.Deployment{Name: "mine", ServedName: "mine", ModelID: model.ID, OwnerAccountID: 1, State: store.DeployStopped}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := second.CreateDeploymentWithRequirements(&store.Deployment{Name: "theirs", ServedName: "theirs", ModelID: model.ID, OwnerAccountID: dora.ID, State: store.DeployStopped}, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.CreatePriorityClass(store.SystemAudit(store.AuditSourceSeed, "tests.prepare"), &store.PriorityClass{Name: "acme-high", Value: 100}); err != nil {
		t.Fatal(err)
	}
	platform := env.API(t)
	admin2, member2 := tenantLogin(t, platform, "second", "dora"), tenantLogin(t, platform, "second", "erin")
	line := func(model string) string {
		return `{"custom_id":"a","method":"POST","url":"/v1/chat/completions","body":{"model":"` + model + `","messages":[]}}` + "\n"
	}
	cases := []struct {
		name   string
		client *testenv.APIClient
		model  string
		fields map[string]string
		want   string
	}{
		{"the member", member2, "theirs", nil, `403 {"code":"ADMINISTRATOR_REQUIRED","error":"administrator role required"}`},
		{"a served name of the default tenant", admin2, "mine", nil,
			`400 {"code":"BATCH_FILE_MODELS_UNKNOWN","error":"The input file names models that no deployment serves: mine. Set a model to send every request to, or deploy these models first","params":{"models":["mine"],"more":0}}`},
		{"a priority class that exists", admin2, "theirs", map[string]string{"priority_class": "acme-high"},
			`403 {"code":"ACTION_NOT_ALLOWED","error":"this account may not choose a request priority class","params":{"action":"priority_classes.assign"}}`},
		{"a priority class that does not", admin2, "theirs", map[string]string{"priority_class": "platinum"},
			`403 {"code":"ACTION_NOT_ALLOWED","error":"this account may not choose a request priority class","params":{"action":"priority_classes.assign"}}`},
	}
	for _, c := range cases {
		if code, raw := consoleUpload(t, c.client, line(c.model), c.fields); fmt.Sprint(code, " ", raw) != c.want {
			t.Errorf("%s: POST /api/v1/batches = %d %s, want %s", c.name, code, raw, c.want)
		}
	}
	code, raw := consoleUpload(t, admin2, line("theirs"), nil)
	var b struct {
		ID            string `json:"id"`
		UserID        uint   `json:"user_id"`
		PriorityClass string `json:"priority_class"`
	}
	if code != http.StatusCreated || json.Unmarshal([]byte(raw), &b) != nil || b.ID == "" || b.UserID != dora.ID || b.PriorityClass != "batch" {
		t.Fatalf("tenant 2's administrator creates a batch for its model = %d %s", code, raw)
	}
	if _, err := second.GetBatch(b.ID); err != nil {
		t.Errorf("tenant 2's batch in its tenant: %v", err)
	}
	if _, err := st.InTenant(store.DefaultTenantID).GetBatch(b.ID); err == nil {
		t.Error("tenant 2's batch is in the default tenant")
	}
	if code, raw := ownershipGet(t, admin2, "/api/v1/batches"); code != http.StatusOK || !bytes.Contains(raw, []byte(b.ID)) {
		t.Errorf("tenant 2's console lists = %d %s", code, raw)
	}
	if code, raw := ownershipGet(t, platform, "/api/v1/batches"); code != http.StatusOK || bytes.Contains(raw, []byte(b.ID)) {
		t.Errorf("the default tenant's console lists = %d %s", code, raw)
	}
	if code, raw := ownershipGet(t, platform, "/api/v1/batches/"+b.ID); code != http.StatusNotFound {
		t.Errorf("the default tenant's console reads tenant 2's batch = %d %s", code, raw)
	}
}
