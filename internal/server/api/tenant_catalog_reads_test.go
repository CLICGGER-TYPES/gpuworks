package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestTenantCatalog' ./internal/server/api/

// catalogTenantRig is a router with a second tenant, whose administrator
// and member sign in with sessions, and a node of the platform's fleet that
// reports an AMD card and is online.
type catalogTenantRig struct {
	*tokenRig
	admin2, member2 string
	node            *store.Node
}

func newCatalogTenantRig(t *testing.T) *catalogTenantRig {
	t.Helper()
	rig := newTokenRig(t, func(d *Deps) { d.Online = func(string) bool { return true } })
	t.Cleanup(func() { _ = rig.st.Close() })
	if err := rig.st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	node, err := rig.st.RegisterNode("fleet-node", store.HashToken("token"), "fleet-node")
	if err != nil {
		t.Fatal(err)
	}
	if err := rig.st.UpdateNodeStatus(node.UUID, proto.NodeStatus{GPUs: []proto.GPUInfo{{Index: 0, UUID: "amd-card", Vendor: "amd", Name: "Radeon 8060S", ArchID: "gfx1151", Healthy: true}}}); err != nil {
		t.Fatal(err)
	}
	if err := rig.st.SetNodeState(node.UUID, store.NodeStateOnline); err != nil {
		t.Fatal(err)
	}
	return &catalogTenantRig{
		tokenRig: rig,
		admin2:   tenantSession(t, rig, 2, "t2-admin", auth.RoleAdmin),
		member2:  tenantSession(t, rig, 2, "t2-member", "user"),
		node:     node,
	}
}

// The template catalog is the platform's and the same for every tenant, so
// a second tenant's administrator and member read it as the default
// tenant's callers do, compatibility with the fleet's online cards included
// (ADR 0136 "后果"). Scoping that compatibility to one node reads the node,
// so node_uuid takes nodes.read too, which no caller outside the default
// tenant has: the answer is the same 403 for a node that exists and for one
// that does not, and never says whether a node is online.
func TestTenantCatalogTemplatesAreReadWithoutANodeScope(t *testing.T) {
	rig := newCatalogTenantRig(t)
	if err := rig.st.ReconcileInferenceCatalog([]store.InferenceModel{templateSupportFixture()}); err != nil {
		t.Fatal(err)
	}
	const compat = "/api/v1/inference-templates/index?compatibility=detected&vendor=amd"
	index := func(bearer, path string) (int, string) {
		rec := rig.do(bearer, http.MethodGet, path, "")
		return rec.Code, strings.TrimSpace(rec.Body.String())
	}
	_, platform := index(rig.session, compat)
	if !strings.Contains(platform, `"model_id":"acme/hardware-support"`) || !strings.Contains(platform, `"detected_compatible":true`) {
		t.Fatalf("the default tenant's index = %s", platform)
	}
	for name, bearer := range map[string]string{"admin": rig.admin2, "member": rig.member2} {
		if code, body := index(bearer, compat); code != http.StatusOK || body != platform {
			t.Errorf("tenant 2 %s: index = %d %s, want the default tenant's answer %s", name, code, body, platform)
		}
		// The refusal comes first: a filter the index would turn down does
		// not change it.
		for _, path := range []string{compat + "&node_uuid=" + rig.node.UUID, compat + "&node_uuid=missing", "/api/v1/inference-templates/index?compatibility=detected&vendor=bogus&node_uuid=missing"} {
			code, body := index(bearer, path)
			if want := `{"code":"ACTION_NOT_ALLOWED","error":"this action is not allowed to the caller","params":{"action":"nodes.read"}}`; code != http.StatusForbidden || body != want {
				t.Errorf("tenant 2 %s: GET %s = %d %s, want 403 %s", name, path, code, body, want)
			}
		}
		for _, path := range []string{
			"/api/v1/inference-templates/summary",
			"/api/v1/inference-templates/chips",
			"/api/v1/inference-templates/chips/resolve",
			"/api/v1/inference-templates/my-chips",
			"/api/v1/inference-templates/organizations",
			"/api/v1/inference-templates/model/acme/hardware-support",
		} {
			if code, body := index(bearer, path); code != http.StatusOK {
				t.Errorf("tenant 2 %s: GET %s = %d %s", name, path, code, body)
			}
		}
	}
	// The default tenant's callers keep the node scope.
	if code, body := index(rig.session, compat+"&node_uuid="+rig.node.UUID); code != http.StatusOK || body != platform {
		t.Errorf("the default tenant's index scoped to its node = %d %s, want %s", code, body, platform)
	}
	if code, body := index(rig.session, compat+"&node_uuid=missing"); code != http.StatusNotFound {
		t.Errorf("the default tenant's index scoped to a missing node = %d %s, want 404", code, body)
	}
}

// The models are the platform's catalog, the same for every tenant, but
// where their files lie is the fleet's: a second tenant's administrator and
// member read the full model list and a model without nodes[] and
// storages[], the rest of the answer as the default tenant's callers get
// it; the default tenant's keep both.
func TestTenantCatalogModelsAreReadWithoutTheirFleetPresence(t *testing.T) {
	rig := newCatalogTenantRig(t)
	model, err := rig.st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "acme/fleet-model", Revision: "main", Name: "fleet-model"})
	if err != nil {
		t.Fatal(err)
	}
	nfs, err := rig.st.CreateStorage(&store.Storage{Name: "models-nfs", Type: proto.StorageNFS, Enabled: true, AllNodes: true,
		Path: "/mnt/gpuworks/models-nfs", Export: "nfs.example.com:/export/models"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	localFileID := uint(0)
	for i, file := range []store.ModelFile{
		{ModelID: model.ID, NodeID: rig.node.ID, Path: "/data/models/fleet-model", State: proto.MFPresent, SizeBytes: 10, Downloaded: 10, TransferID: "transfer-1"},
		{ModelID: model.ID, StorageID: nfs.ID, Path: store.SharedModelRelPath(model), State: proto.MFPresent, SizeBytes: 10},
	} {
		if _, err := rig.st.UpsertModelFile(&file); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			localFileID = file.ID
		}
	}
	if localFileID == 0 {
		t.Fatal("the local model file was not assigned an id by the store")
	}
	read := func(bearer, path string) string {
		t.Helper()
		rec := rig.do(bearer, http.MethodGet, path, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body)
		}
		return strings.TrimSpace(rec.Body.String())
	}
	one := "/api/v1/models/" + itoa(model.ID)
	var created struct {
		CreatedAt string `json:"created_at"`
	}
	platform := read(rig.session, one)
	if err := json.Unmarshal([]byte(platform), &created); err != nil {
		t.Fatal(err)
	}
	head := `{"id":` + itoa(model.ID) + `,"source":"huggingface","source_id":"acme/fleet-model","revision":"main","name":"fleet-model","arch":"","quant_label":"","weight_gib":0,"operations":[],"input_modalities":[],"created_at":"` + created.CreatedAt + `"`
	presence := `,"nodes":[{"file_id":` + itoa(localFileID) + `,"node_uuid":"` + rig.node.UUID + `","node_name":"fleet-no","state":"present","path":"/data/models/fleet-model","progress":1,"size_bytes":10,"downloaded":10,"transferred_bytes":0,"rate_bps":0,"acquisition":"","transfer_id":"transfer-1","storage_id":1,"storage_name":"default","storage_type":"local","deletable":true}]` +
		`,"storages":[{"storage_id":` + itoa(nfs.ID) + `,"storage_name":"models-nfs","storage_type":"nfs","path":"acme/fleet-model","state":"present","acquisition":"","size_bytes":10,"downloaded":0,"progress":0,"rate_bps":0,"ready_nodes":0,"cached_nodes":0,"writable":false}]`
	if want := head + presence + `}`; platform != want {
		t.Errorf("the default tenant's model = %s, want %s", platform, want)
	}
	if got, want := read(rig.session, "/api/v1/models"), `{"items":[`+head+presence+`}],"total":1}`; got != want {
		t.Errorf("the default tenant's model list = %s, want %s", got, want)
	}
	for name, bearer := range map[string]string{"admin": rig.admin2, "member": rig.member2} {
		if got, want := read(bearer, one), head+`}`; got != want {
			t.Errorf("tenant 2 %s: model = %s, want %s", name, got, want)
		}
		if got, want := read(bearer, "/api/v1/models"), `{"items":[`+head+`}],"total":1}`; got != want {
			t.Errorf("tenant 2 %s: model list = %s, want %s", name, got, want)
		}
		// The paged list and the presence summary already leave the rows
		// out for everyone; they answer as for the default tenant.
		for _, path := range []string{"/api/v1/models?page=1&page_size=20", "/api/v1/models/presence?ids=" + itoa(model.ID)} {
			if got, want := read(bearer, path), read(rig.session, path); got != want {
				t.Errorf("tenant 2 %s: GET %s = %s, want the default tenant's %s", name, path, got, want)
			}
		}
	}
}

// The image catalog is the platform's and the same for every tenant, but
// what uses an image and which nodes hold it are not: a second tenant's
// administrator and member read reference_count over their tenant's own
// deployments and unfinished instances (and the catalog's models bound to
// the image), and no per-node rows. The default tenant's callers count
// every tenant's and see every node.
func TestTenantCatalogImagesCountOnlyTheTenantsReferences(t *testing.T) {
	rig := newCatalogTenantRig(t)
	const ref = "example/runner:1"
	image, err := rig.st.UpsertImage(&store.Image{ImageRef: ref, Name: "runner", Engine: "vllm", Enabled: true, Source: "custom"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rig.st.UpsertImageNode(&store.ImageNode{ImageVersionID: image.ID, NodeID: rig.node.ID, State: store.ImageStatePresent}); err != nil {
		t.Fatal(err)
	}
	for i, tenant := range []store.TenantID{store.DefaultTenantID, store.DefaultTenantID, 2} {
		if err := rig.st.DB().Create(&store.Deployment{TenantID: tenant, OwnerAccountID: 1, Name: "d" + itoa(uint(i)), State: "running", Image: ref}).Error; err != nil {
			t.Fatal(err)
		}
	}
	read := func(bearer, path string) string {
		t.Helper()
		rec := rig.do(bearer, http.MethodGet, path, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body)
		}
		return strings.TrimSpace(rec.Body.String())
	}
	series := "/api/v1/images/" + itoa(image.SeriesID)
	platform := read(rig.session, series)
	var held struct {
		Versions []struct {
			Nodes []struct {
				UpdatedAt string `json:"updated_at"`
			} `json:"nodes"`
		} `json:"versions"`
	}
	if err := json.Unmarshal([]byte(platform), &held); err != nil || len(held.Versions) != 1 || len(held.Versions[0].Nodes) != 1 {
		t.Fatalf("the default tenant's image = %s (%v)", platform, err)
	}
	version := func(references, nodes string) string {
		return `{"id":` + itoa(image.ID) + `,"series_id":` + itoa(image.SeriesID) + `,"purpose":"inference","name":"runner","engine":"vllm","framework":"","image_ref":"example/runner:1","source":"custom","deprecated":false,"enabled":true,"rolling_tag":false,"upstream_gone":false,"effective_enabled":true,` +
			`"reference_count":` + references + `,"local_runtime_size_bytes":0,"local_size_known_nodes":0,"present_nodes":1,"total_nodes":1` + nodes + `}`
	}
	seriesOf := func(versions string) string {
		return `{"id":` + itoa(image.SeriesID) + `,"name":"runner","engine":"vllm","purpose":"inference","source":"custom","enabled":true,"version_count":1,"present_nodes":1,"total_nodes":1` + versions + `}`
	}
	nodes := `,"nodes":[{"node_uuid":"` + rig.node.UUID + `","node_name":"fleet-no","node_state":"online","state":"present","updated_at":"` + held.Versions[0].Nodes[0].UpdatedAt + `"}]`
	for _, c := range []struct {
		who, bearer, references, nodes string
	}{
		{"the default tenant's administrator", rig.session, "3", nodes},
		{"tenant 2's administrator", rig.admin2, "1", ""},
		{"tenant 2's member", rig.member2, "1", ""},
	} {
		if got, want := read(c.bearer, series), seriesOf(`,"versions":[`+version(c.references, c.nodes)+`]`); got != want {
			t.Errorf("%s: image = %s, want %s", c.who, got, want)
		}
		if got, want := read(c.bearer, "/api/v1/images/versions"), `{"items":[`+version(c.references, "")+`],"total":1}`; got != want {
			t.Errorf("%s: image versions = %s, want %s", c.who, got, want)
		}
		if got, want := read(c.bearer, "/api/v1/images"), `{"items":[`+seriesOf("")+`],"total":1}`; got != want {
			t.Errorf("%s: images = %s, want %s", c.who, got, want)
		}
	}
}

// Every catalog read answers another tenant's callers as it answers the
// default tenant's when the thing is missing, the method is wrong or no one
// is signed in: a missing model, image or template is 404, a write on a
// read route is 405, an anonymous read is 401.
func TestTenantCatalogReadsRefuseAsForEveryone(t *testing.T) {
	rig := newCatalogTenantRig(t)
	const (
		notFound      = `{"code":"NOT_FOUND","error":"not found"}`
		notAllowed    = `{"code":"METHOD_NOT_ALLOWED","error":"Method Not Allowed"}`
		authenticated = `{"code":"AUTHENTICATION_REQUIRED","error":"authentication required"}`
	)
	type refusal struct {
		bearer, method, path string
		code                 int
		body                 string
	}
	var cases []refusal
	// The default tenant's administrator and tenant 2's callers ask the same.
	for _, bearer := range []string{rig.session, rig.admin2, rig.member2} {
		cases = append(cases,
			refusal{bearer, http.MethodGet, "/api/v1/models/999999", http.StatusNotFound, notFound},
			refusal{bearer, http.MethodGet, "/api/v1/images/999999", http.StatusNotFound, notFound},
			refusal{bearer, http.MethodGet, "/api/v1/inference-templates/model/acme/none", http.StatusNotFound, notFound},
			refusal{bearer, http.MethodPut, "/api/v1/models/999999", http.StatusMethodNotAllowed, notAllowed},
			refusal{bearer, http.MethodPut, "/api/v1/images/999999", http.StatusMethodNotAllowed, notAllowed},
			refusal{bearer, http.MethodPut, "/api/v1/inference-templates/model/acme/none", http.StatusMethodNotAllowed, notAllowed},
		)
	}
	cases = append(cases,
		refusal{"", http.MethodGet, "/api/v1/models", http.StatusUnauthorized, authenticated},
		refusal{"", http.MethodGet, "/api/v1/images", http.StatusUnauthorized, authenticated},
		refusal{"", http.MethodGet, "/api/v1/inference-templates/index", http.StatusUnauthorized, authenticated},
	)
	for _, c := range cases {
		rec := rig.do(c.bearer, c.method, c.path, "")
		if got := strings.TrimSpace(rec.Body.String()); rec.Code != c.code || got != c.body {
			t.Errorf("%s %s = %d %s, want %d %s", c.method, c.path, rec.Code, got, c.code, c.body)
		}
	}
}
