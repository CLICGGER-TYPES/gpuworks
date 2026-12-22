package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

const (
	templateReadFailed  = `{"code":"INTERNAL_ERROR","error":"injected read failure"}`
	templateMissing     = `{"code":"NOT_FOUND","error":"not found"}`
	templateArchAlone   = `{"code":"BAD_REQUEST","error":"arch_id requires gpu"}`
	templateCCInvalid   = `{"code":"BAD_REQUEST","error":"cc must be positive and requires gpu"}`
	templateScopeVendor = `{"code":"BAD_REQUEST","error":"compatibility=detected requires a known vendor"}`
	brokenGPUPredicate  = "spec nv-general has invalid gpus predicate: "
)

// templateFaults fails the catalog's, the nodes' or the cards' reads while
// its field is set.
type templateFaults struct{ catalog, nodes, cards bool }

func newTemplateFaults(t *testing.T, st *store.Store) *templateFaults {
	t.Helper()
	f := &templateFaults{}
	failReads(t, st, "inference_models", &f.catalog)
	failReads(t, st, "nodes", &f.nodes)
	// The distinct cards are scanned as rows, not queried into entities.
	const name = "test:template_cards_failure"
	if err := st.DB().Callback().Row().Before("gorm:row").Register(name, func(tx *gorm.DB) {
		if f.cards && tx.Statement.Table == "gpus" {
			_ = tx.AddError(errors.New("injected read failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DB().Callback().Row().Remove(name) })
	return f
}

func templateAnswersFixture(t *testing.T, model store.InferenceModel) (*apiHandlers, *store.Store, *templateFaults) {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.ReconcileInferenceCatalog([]store.InferenceModel{model}); err != nil {
		t.Fatal(err)
	}
	return &apiHandlers{d: Deps{Store: st}}, st, newTemplateFaults(t, st)
}

func templateNode(t *testing.T, st *store.Store, uuid, state string, cards ...store.GPU) {
	t.Helper()
	node, err := st.RegisterNode(uuid, store.HashToken(uuid), uuid)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(node).Update("state", state).Error; err != nil {
		t.Fatal(err)
	}
	for i, card := range cards {
		card.NodeID, card.Index, card.UUID = node.ID, i, uuid+string(rune('a'+i))
		if err := st.DB().Create(&card).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func templateGet(handler http.HandlerFunc, query string, claims auth.Claims) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	handler(rec, as(httptest.NewRequest(http.MethodGet, "/?"+query, nil), claims))
	return rec
}

var templateMember = auth.Claims{UserID: 2, Username: "member", Role: "user", TenantID: uint(store.DefaultTenantID)}

func wantTemplateAnswer(t *testing.T, handler http.HandlerFunc, query string, status int, answer string) {
	t.Helper()
	rec := templateGet(handler, query, templateMember)
	if rec.Code != status || strings.TrimSpace(rec.Body.String()) != answer {
		t.Fatalf("%q = %d %s, want %d %s", query, rec.Code, rec.Body, status, answer)
	}
}

func wantBrokenPredicate(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var answer struct{ Code, Error string }
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	if rec.Code != status || answer.Code != code || !strings.HasPrefix(answer.Error, brokenGPUPredicate) {
		t.Fatalf("answer = %d %s, want %d %s about %q", rec.Code, rec.Body, status, code, brokenGPUPredicate)
	}
}

func getTemplateDetail(h *apiHandlers, modelID string) *httptest.ResponseRecorder {
	route := chi.NewRouteContext()
	route.URLParams.Add("*", modelID)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	h.getInferenceTemplate(rec, req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, route)))
	return rec
}

// The four lists refuse a filter alike: the catalog is read first, then
// arch_id is judged, then cc.
func TestTemplateFilterRefusalAnswers(t *testing.T) {
	h, _, faults := templateAnswersFixture(t, templateSupportFixture())
	for name, handler := range map[string]http.HandlerFunc{
		"list": h.listInferenceTemplates, "index": h.listInferenceTemplateIndex,
		"organizations": h.listInferenceTemplateOrganizations, "summary": h.summarizeInferenceTemplates,
	} {
		t.Run(name, func(t *testing.T) {
			for _, query := range []string{"arch_id=gfx1151", "arch_id=gfx1151&cc=abc", "arch_id=gfx1151&gpu=+"} {
				wantTemplateAnswer(t, handler, query, http.StatusBadRequest, templateArchAlone)
			}
			for _, query := range []string{"cc=9.0", "gpu=H100&cc=abc", "gpu=H100&cc=0", "gpu=H100&cc=-1", "gpu=H100&cc=NaN", "gpu=H100&cc=Inf"} {
				wantTemplateAnswer(t, handler, query, http.StatusBadRequest, templateCCInvalid)
			}
			// A filter that keeps nothing is still judged.
			wantTemplateAnswer(t, handler, "q=nothing&weight_repo=org/none&cc=abc", http.StatusBadRequest, templateCCInvalid)
			faults.catalog = true
			defer func() { faults.catalog = false }()
			wantTemplateAnswer(t, handler, "cc=abc", http.StatusInternalServerError, templateReadFailed)
		})
	}
}

// The page is judged before the catalog is read.
func TestTemplateListJudgesThePageFirst(t *testing.T) {
	h, _, faults := templateAnswersFixture(t, templateSupportFixture())
	faults.catalog = true
	rec := templateGet(h.listInferenceTemplates, "page=0&cc=abc", templateMember)
	if rec.Code != http.StatusBadRequest || codeOfBody(rec) != ErrorListPageInvalid {
		t.Fatalf("answer = %d %s, want 400 %s", rec.Code, rec.Body, ErrorListPageInvalid)
	}
}

// What each filter keeps, counted in specs and models. Only the list reads
// the weight filter.
func TestTemplateFilterKeeps(t *testing.T) {
	model := templateSupportFixture()
	model.Specs[0].WeightSources = `[{"provider":"huggingface","repo_id":"org/weights","revision":"abc"}]`
	h, _, _ := templateAnswersFixture(t, model)
	const none = `{"deployable":0,"models":0}`
	for query, answer := range map[string]string{
		"":                                    `{"deployable":5,"models":1}`,
		"q=+HARDWARE+":                        `{"deployable":5,"models":1}`,
		"q=other":                             none,
		"engine=SGLang":                       `{"deployable":1,"models":1}`,
		"source=Upstream":                     `{"deployable":5,"models":1}`,
		"source=user":                         none,
		"gpu=H100&cc=9.0":                     `{"deployable":2,"models":1}`,
		"gpu=H100&cc=9&vendor=nvidia":         `{"deployable":2,"models":1}`,
		"gpu=H100&cc=9&engine=sglang":         `{"deployable":1,"models":1}`,
		"gpu=H100&cc=9&vendor=amd":            none,
		"weight_repo=org/none":                `{"deployable":5,"models":1}`,
		"vendor=amd":                          `{"deployable":5,"models":1}`,
		"gpu=8060S&vendor=amd&arch_id=gfx942": none,
	} {
		wantTemplateAnswer(t, h.summarizeInferenceTemplates, query, http.StatusOK, answer)
	}
	for query, want := range map[string][]string{
		"weight_provider=huggingface&weight_repo=org/weights&weight_revision=abc":               {"nv-general"},
		"weight_provider=huggingface&weight_repo=org/weights":                                   nil,
		"weight_provider=modelscope&weight_repo=org/weights&weight_revision=abc":                nil,
		"weight_provider=huggingface&weight_repo=org/weights&weight_revision=abc&engine=sglang": nil,
	} {
		rec := templateGet(h.listInferenceTemplates, query, templateMember)
		var page dto.InferenceTemplatePage
		if err := json.Unmarshal(rec.Body.Bytes(), &page); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("%q = %d %s (%v)", query, rec.Code, rec.Body, err)
		}
		var got []string
		for _, item := range page.Items {
			for _, spec := range item.Specs {
				got = append(got, spec.Name)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%q keeps %v, want %v", query, got, want)
		}
	}
}

// A stored spec whose predicate cannot be read is a bad request to a GPU
// filter and a server failure to the index's compatibility and the detail.
func TestTemplateWithABrokenPredicate(t *testing.T) {
	model := templateSupportFixture()
	model.Specs[0].GPUs = `[]`
	h, st, _ := templateAnswersFixture(t, model)
	if rec := templateGet(h.summarizeInferenceTemplates, "", templateMember); rec.Code != http.StatusOK {
		t.Fatalf("summary without a GPU = %d %s", rec.Code, rec.Body)
	}
	for _, query := range []string{"gpu=H100", "gpu=H100&vendor=nvidia"} {
		wantBrokenPredicate(t, templateGet(h.summarizeInferenceTemplates, query, templateMember), http.StatusBadRequest, "BAD_REQUEST")
	}
	wantBrokenPredicate(t, templateGet(h.listInferenceTemplateIndex, "compatibility=detected&vendor=nvidia", templateMember), http.StatusInternalServerError, "INTERNAL_ERROR")
	if rec := getTemplateDetail(h, model.ModelID); rec.Code != http.StatusOK {
		t.Fatalf("detail without a detected card = %d %s", rec.Code, rec.Body)
	}
	templateNode(t, st, "broken-node", store.NodeStateOnline, store.GPU{Vendor: "nvidia", Name: "NVIDIA H100", ComputeCapability: "9.0"})
	wantBrokenPredicate(t, getTemplateDetail(h, model.ModelID), http.StatusInternalServerError, "INTERNAL_ERROR")
}

// The index answers in this order: whether the caller may name a node, the
// catalog, the filter, the scope, the node or pool.
func TestTemplateIndexScopeRefusals(t *testing.T) {
	h, st, faults := templateAnswersFixture(t, templateSupportFixture())
	templateNode(t, st, "known", store.NodeStateOnline, store.GPU{Vendor: "nvidia", Name: "NVIDIA H100", ComputeCapability: "9.0"})
	const detected = "compatibility=detected&vendor=nvidia"

	faults.catalog = true
	outsider := auth.Claims{UserID: 9, Username: "outsider", Role: "user", TenantID: uint(store.DefaultTenantID) + 1}
	if rec := templateGet(h.listInferenceTemplateIndex, "node_uuid=known&cc=abc", outsider); rec.Code != http.StatusForbidden {
		t.Fatalf("another tenant's caller = %d %s, want 403", rec.Code, rec.Body)
	}
	wantTemplateAnswer(t, h.listInferenceTemplateIndex, "compatibility=bogus&cc=abc", http.StatusInternalServerError, templateReadFailed)
	faults.catalog = false

	faults.nodes, faults.cards = true, true
	wantTemplateAnswer(t, h.listInferenceTemplateIndex, "compatibility=bogus&cc=abc&node_uuid=missing", http.StatusBadRequest, templateCCInvalid)
	for _, query := range []string{"compatibility=bogus&vendor=nvidia", "compatibility=detected", "compatibility=detected&vendor=unknown&node_uuid=missing"} {
		wantTemplateAnswer(t, h.listInferenceTemplateIndex, query, http.StatusBadRequest, templateScopeVendor)
	}
	// A node named without a compatibility is not read.
	if rec := templateGet(h.listInferenceTemplateIndex, "node_uuid=known&vendor=nvidia", templateMember); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "detected_compatible") {
		t.Fatalf("index without a compatibility = %d %s", rec.Code, rec.Body)
	}
	wantTemplateAnswer(t, h.listInferenceTemplateIndex, detected+"&node_uuid=known", http.StatusInternalServerError, templateReadFailed)
	wantTemplateAnswer(t, h.listInferenceTemplateIndex, detected, http.StatusInternalServerError, templateReadFailed)
	faults.cards = false
	h.d.Online = func(string) bool { return true }
	wantTemplateAnswer(t, h.listInferenceTemplateIndex, detected, http.StatusInternalServerError, templateReadFailed)
	faults.nodes = false
	wantTemplateAnswer(t, h.listInferenceTemplateIndex, detected+"&node_uuid=missing", http.StatusNotFound, templateMissing)
}

// A node counts while its agent has a session, whatever its row says; only
// without sessions to ask does the row decide. Equal cards count once.
func TestTemplateIndexCountsConnectedCards(t *testing.T) {
	h, st, _ := templateAnswersFixture(t, templateSupportFixture())
	h100 := store.GPU{Vendor: "nvidia", Name: "NVIDIA H100", ComputeCapability: "9.0"}
	templateNode(t, st, "connected", store.NodeStateOffline, h100, h100, store.GPU{Vendor: "amd", Name: "Radeon 8060S", ArchID: "gfx1151"})
	templateNode(t, st, "stale", store.NodeStateOnline, store.GPU{Vendor: "nvidia", Name: "NVIDIA A100", ComputeCapability: "8.0"})
	sessions := func(uuid string) bool { return uuid == "connected" }
	hopper, ampere := []string{"nv-general", "nv-specific"}, []string{"nv-general"}
	for _, tc := range []struct {
		name, node string
		online     func(string) bool
		cards      []string
		compatible []string
	}{
		{"pool by session", "", sessions, []string{"NVIDIA H100/9"}, hopper},
		{"pool by row", "", nil, []string{"NVIDIA A100/8"}, ampere},
		{"connected node", "connected", sessions, []string{"NVIDIA H100/9", "NVIDIA H100/9"}, hopper},
		{"node without a session", "stale", sessions, nil, nil},
		{"online row", "stale", nil, []string{"NVIDIA A100/8"}, ampere},
		{"offline row", "connected", nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.d.Online = tc.online
			rec := templateGet(h.listInferenceTemplateIndex, "compatibility=detected&vendor=NVIDIA&node_uuid="+tc.node, templateMember)
			var index dto.InferenceTemplateIndex
			if err := json.Unmarshal(rec.Body.Bytes(), &index); rec.Code != http.StatusOK || err != nil {
				t.Fatalf("index = %d %s (%v)", rec.Code, rec.Body, err)
			}
			var cards, compatible []string
			for _, card := range index.Hardware {
				if card.Vendor != "nvidia" || card.Key == "" || card.DisplayName == "" || card.Architecture == "" {
					t.Fatalf("card = %+v", card)
				}
				cards = append(cards, card.Name+"/"+card.CC)
			}
			for _, item := range index.Items {
				for _, profile := range item.Profiles {
					if profile.DetectedCompatible == nil {
						t.Fatalf("profile %s says nothing about the detected cards", profile.Name)
					}
					if *profile.DetectedCompatible {
						compatible = append(compatible, profile.Name)
					}
				}
			}
			if !slices.Equal(cards, tc.cards) || !slices.Equal(compatible, tc.compatible) {
				t.Fatalf("cards %q run %q, want %q run %q", cards, compatible, tc.cards, tc.compatible)
			}
		})
	}
}

// A template that cannot be read is a missing one; cards that cannot be read
// are a server failure. With no card detected every engine is offered and
// vLLM preferred.
func TestTemplateDetailSupportAnswers(t *testing.T) {
	h, _, faults := templateAnswersFixture(t, templateSupportFixture())
	want := func(modelID string, status int, answer string) {
		t.Helper()
		if rec := getTemplateDetail(h, modelID); rec.Code != status || strings.TrimSpace(rec.Body.String()) != answer {
			t.Fatalf("detail of %s = %d %s, want %d %s", modelID, rec.Code, rec.Body, status, answer)
		}
	}
	faults.cards = true
	want("acme/none", http.StatusNotFound, templateMissing)
	want("acme/hardware-support", http.StatusInternalServerError, templateReadFailed)
	faults.catalog = true
	want("acme/hardware-support", http.StatusNotFound, `{"code":"NOT_FOUND","error":"injected read failure"}`)
	faults.catalog, faults.cards = false, false
	rec := getTemplateDetail(h, "acme/hardware-support")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"detected_support":{"preferred_engine":"vllm","warnings":[]}`) {
		t.Fatalf("detail = %d %s", rec.Code, rec.Body)
	}
}

// Which questions about a custom chip read the detected cards, and which the
// catalog after them: a question answered earlier is not failed by a read.
func TestResolveTemplateChipReads(t *testing.T) {
	h := chipResolveTestHandlers(t)
	faults := newTemplateFaults(t, h.d.Store)
	for _, tc := range []struct {
		query, status string
		reads         int // 0: none, 1: the detected cards, 2: the catalog too
	}{
		{"", "profiles", 0},
		{"vendor=nvidia", "invalid", 0},
		{"name=H100", "vendor_required", 0},
		{"name=H100&vendor=bogus", "invalid", 0},
		{"name=H800D&vendor=nvidia", "invalid", 0},
		{"name=MI308X&vendor=amd&arch_id=bad+arch", "invalid", 0},
		{"name=M890&vendor=nvidia", "vendor_conflict", 1},
		{"name=H100&vendor=nvidia", "detected_duplicate", 1},
		{"name=BW999&vendor=hygon", "detected_duplicate", 1},
		{"name=H20&vendor=nvidia", "catalog_match", 2},
		{"name=H800D&vendor=nvidia&cc=9.0", "custom_valid", 2},
		{"name=MI308X&vendor=amd&arch_id=GFX950", "custom_valid", 2},
	} {
		t.Run(tc.query, func(t *testing.T) {
			for reads, broken := range []*bool{&faults.cards, &faults.catalog} {
				*broken = true
				rec := templateGet(h.resolveTemplateChip, tc.query, templateMember)
				*broken = false
				if tc.reads > reads {
					if rec.Code != http.StatusInternalServerError || strings.TrimSpace(rec.Body.String()) != templateReadFailed {
						t.Fatalf("with read %d failing = %d %s, want 500", reads+1, rec.Code, rec.Body)
					}
					continue
				}
				var resolution dto.TemplateChipResolution
				if err := json.Unmarshal(rec.Body.Bytes(), &resolution); rec.Code != http.StatusOK || err != nil || resolution.Status != tc.status {
					t.Fatalf("with read %d failing = %d %s (%v), want %s", reads+1, rec.Code, rec.Body, err, tc.status)
				}
			}
			rec := templateGet(h.resolveTemplateChip, tc.query, templateMember)
			if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), `{"status":"`+tc.status+`"`) {
				t.Fatalf("answer = %d %s, want %s", rec.Code, rec.Body, tc.status)
			}
		})
	}
}

// A chip of another vendor says whether the server has seen it, and carries
// neither a chip of its own nor a preview.
func TestResolveTemplateChipConflictWithADetectedCard(t *testing.T) {
	h := chipResolveTestHandlers(t)
	rec := templateGet(h.resolveTemplateChip, "vendor=nvidia&name=ZW810E", templateMember)
	var resolution dto.TemplateChipResolution
	if err := json.Unmarshal(rec.Body.Bytes(), &resolution); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || resolution.Status != "vendor_conflict" || resolution.SuggestedVendor != "ppu" || !resolution.SuggestedDetected ||
		resolution.SuggestedChip == nil || resolution.SuggestedChip.Name != "PPU ZW810E" || resolution.Chip != nil || resolution.MatchPreview != nil {
		t.Fatalf("answer = %d %s", rec.Code, rec.Body)
	}
}

func TestDetectedTemplateChipsUnreadable(t *testing.T) {
	h, _, faults := templateAnswersFixture(t, templateSupportFixture())
	wantTemplateAnswer(t, h.listDetectedTemplateChips, "", http.StatusOK, `{"items":[],"total":0}`)
	faults.cards = true
	wantTemplateAnswer(t, h.listDetectedTemplateChips, "", http.StatusInternalServerError, templateReadFailed)
}
