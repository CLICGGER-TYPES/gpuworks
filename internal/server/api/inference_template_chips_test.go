package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func chipResolveTestHandlers(t *testing.T) *apiHandlers {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, "chip_resolve"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	chatModel := flatAPIFixture("acme/chat-llm", "nvidia-hopper")
	chatModel.Specs = []store.InferenceSpecRow{
		{
			Name: "nvidia-hopper", Engine: "vllm", Image: "vllm/vllm-openai:latest", Quantization: "fp8",
			WeightSources: `[{"provider":"huggingface","repo_id":"acme/chat-llm"}]`,
			GPUs:          `{"vendor":"nvidia","cc":">=9.0"}`,
			APIContract:   `{"operations":[{"type":"openai.chat","endpoint":"/v1/chat/completions","mode":"stream"}]}`,
			Args:          `[]`, Env: `{}`, PreStartArgv: `[]`,
		},
		{
			Name: "nvidia-sglang", Engine: "sglang", Image: "lmsysorg/sglang:latest", Quantization: "bf16",
			WeightSources: `[{"provider":"huggingface","repo_id":"acme/chat-llm"}]`,
			GPUs:          `{"vendor":"nvidia","cc":">=8.0"}`,
			APIContract:   `{"operations":[{"type":"openai.chat","endpoint":"/v1/chat/completions","mode":"stream"}]}`,
			Args:          `[]`, Env: `{}`, PreStartArgv: `[]`,
		},
		{
			Name: "hygon-k100", Engine: "vllm", Image: "hygon/vllm:latest", Quantization: "bf16",
			WeightSources: `[{"provider":"modelscope","repo_id":"acme/chat-llm"}]`,
			GPUs:          `{"vendor":"hygon","name":"^K100([ _-]?AI)?$"}`,
			APIContract:   `{"operations":[{"type":"openai.chat","endpoint":"/v1/chat/completions","mode":"stream"}]}`,
			Args:          `[]`, Env: `{}`, PreStartArgv: `[]`,
		},
	}

	embedModel := flatAPIFixture("acme/embed-m3", "nvidia-embed")
	embedModel.Specs = []store.InferenceSpecRow{
		{
			Name: "nvidia-embed", Engine: "vllm", Image: "vllm/vllm-openai:latest", Quantization: "fp16",
			WeightSources: `[{"provider":"huggingface","repo_id":"acme/embed-m3"}]`,
			GPUs:          `{"vendor":"nvidia","cc":">=8.0"}`,
			APIContract:   `{"operations":[{"type":"openai.embeddings","endpoint":"/v1/embeddings","mode":"sync"}]}`,
			Args:          `[]`, Env: `{}`, PreStartArgv: `[]`,
		},
	}

	if err := st.ReconcileInferenceCatalog([]store.InferenceModel{chatModel, embedModel}); err != nil {
		t.Fatal(err)
	}

	node, err := st.RegisterNode("node-mixed", store.HashToken("token"), "mixed-host")
	if err != nil {
		t.Fatal(err)
	}
	for _, gpu := range []store.GPU{
		{NodeID: node.ID, Index: 0, UUID: "gpu-h100", Name: "NVIDIA H100", Vendor: "nvidia", ComputeCapability: "9.0", MemoryTotal: 80 << 30},
		// Domestic probes report ArchID alongside Name; ChipKey must still match catalog & custom inputs.
		{NodeID: node.ID, Index: 1, UUID: "npu-910c", Name: "Ascend 910C", Vendor: "ascend", ArchID: "910C", MemoryTotal: 64 << 30},
		{NodeID: node.ID, Index: 2, UUID: "dcu-k100ai", Name: "K100_AI", Vendor: "hygon", ArchID: "K100_AI", MemoryTotal: 64 << 30},
		{NodeID: node.ID, Index: 3, UUID: "dcu-bw999", Name: "BW999", Vendor: "hygon", ArchID: "BW999", MemoryTotal: 64 << 30},
		// Probe names that are aliases of differently-spelled catalog entries (e.g. hyphen vs space).
		{NodeID: node.ID, Index: 4, UUID: "ppu-zw810e", Name: "PPU-ZW810E", Vendor: "ppu", ArchID: "Beethoven", MemoryTotal: 96 << 30},
		{NodeID: node.ID, Index: 5, UUID: "npu-910b4", Name: "910B4", Vendor: "ascend", ArchID: "910B4", MemoryTotal: 64 << 30},
	} {
		if err := st.DB().Create(&gpu).Error; err != nil {
			t.Fatal(err)
		}
	}
	return &apiHandlers{d: Deps{Store: st}}
}

func TestResolveTemplateChipCoversAllStatusesAndDomesticDuplicates(t *testing.T) {
	h := chipResolveTestHandlers(t)

	resolve := func(params url.Values) dto.TemplateChipResolution {
		t.Helper()
		rec := httptest.NewRecorder()
		h.resolveTemplateChip(rec, httptest.NewRequest(http.MethodGet, "/api/v1/inference-templates/chips/resolve?"+params.Encode(), nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("resolve %s status=%d body=%s", params.Encode(), rec.Code, rec.Body.String())
		}
		var out dto.TemplateChipResolution
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode resolve: %v", err)
		}
		return out
	}

	// 1. Unknown chip or ambiguous cross-vendor chip without vendor must NOT guess.
	for _, name := range []string{"FutureX-999", "Quadro P800"} {
		res := resolve(url.Values{"name": {name}})
		if res.Status != "vendor_required" || res.SuggestedVendor != "" {
			t.Fatalf("%s without vendor = %+v, want vendor_required with empty suggested_vendor", name, res)
		}
	}

	// 2. Unambiguous NVIDIA variant suggests NVIDIA.
	hint := resolve(url.Values{"name": {"H800D"}})
	if hint.Status != "vendor_required" || hint.SuggestedVendor != accelerator.VendorNVIDIA {
		t.Fatalf("H800D without vendor = %+v, want suggested_vendor=nvidia", hint)
	}

	// 3. Cross-vendor conflict: M890 under NVIDIA -> PPU M890.
	conflict := resolve(url.Values{"vendor": {"nvidia"}, "name": {"M890"}})
	if conflict.Status != "vendor_conflict" || conflict.SuggestedChip == nil || conflict.SuggestedChip.Name != "PPU M890" || conflict.SuggestedDetected {
		t.Fatalf("M890 under nvidia = %+v, want vendor_conflict -> PPU M890", conflict)
	}

	// 4. Detected duplicates across NVIDIA and domestic vendors whose probes report ArchID.
	for _, tc := range []struct {
		vendor, name string
	}{
		{"nvidia", "H100"},
		{"ascend", "Ascend 910C"},
		{"ascend", "910C"},
		{"hygon", "K100AI"},
		{"hygon", "Hygon K100_AI"},
		{"hygon", "Hygon BW999"},
		{"ppu", "PPU-ZW810E"},
		{"ppu", "ZW810E"},
		{"ppu", "PPU ZW810E"},
		{"ascend", "910B4"},
	} {
		dup := resolve(url.Values{"vendor": {tc.vendor}, "name": {tc.name}})
		if dup.Status != "detected_duplicate" || !dup.SuggestedDetected {
			t.Fatalf("%s/%s duplicate = %+v, want detected_duplicate", tc.vendor, tc.name, dup)
		}
	}

	// 5. Catalog match via alias: H20 under NVIDIA -> matches both fixture models (3 specs total).
	catHit := resolve(url.Values{"vendor": {"nvidia"}, "name": {"H20"}})
	if catHit.Status != "catalog_match" || catHit.SuggestedChip == nil || catHit.SuggestedChip.Name != "NVIDIA H20" ||
		catHit.MatchPreview == nil || catHit.MatchPreview.Models != 2 || catHit.MatchPreview.Deployable != 3 {
		t.Fatalf("H20 catalog match = %+v, want 2 models / 3 specs", catHit)
	}

	// 6. Server-owned validation errors use ADR 0067 constants.
	missingName := resolve(url.Values{"vendor": {"nvidia"}})
	if missingName.Status != "invalid" || missingName.FieldErrors["name"] != messages.ChipFieldErrorNameRequired {
		t.Fatalf("missing name = %+v, want %s", missingName, messages.ChipFieldErrorNameRequired)
	}
	tooLongName := resolve(url.Values{"vendor": {"nvidia"}, "name": {strings.Repeat("X", 81)}})
	if tooLongName.Status != "invalid" || tooLongName.FieldErrors["name"] != messages.ChipFieldErrorNameTooLong {
		t.Fatalf("81-rune name = %+v, want %s", tooLongName, messages.ChipFieldErrorNameTooLong)
	}
	missingCC := resolve(url.Values{"vendor": {"nvidia"}, "name": {"H800D"}})
	if missingCC.Status != "invalid" || missingCC.FieldErrors["cc"] != messages.ChipFieldErrorCCRequired {
		t.Fatalf("H800D without CC = %+v, want %s", missingCC, messages.ChipFieldErrorCCRequired)
	}
	badCC := resolve(url.Values{"vendor": {"nvidia"}, "name": {"H800D"}, "cc": {"99"}})
	if badCC.Status != "invalid" || badCC.FieldErrors["cc"] != messages.ChipFieldErrorCCInvalid {
		t.Fatalf("H800D with cc=99 = %+v, want %s", badCC, messages.ChipFieldErrorCCInvalid)
	}
	badArch := resolve(url.Values{"vendor": {"amd"}, "name": {"MI308X"}, "arch_id": {"bad arch!"}})
	if badArch.Status != "invalid" || badArch.FieldErrors["arch_id"] != messages.ChipFieldErrorArchIDInvalid {
		t.Fatalf("MI308X with invalid arch_id = %+v, want %s", badArch, messages.ChipFieldErrorArchIDInvalid)
	}
	badVendor := resolve(url.Values{"vendor": {"bogus"}, "name": {"X1"}})
	if badVendor.Status != "invalid" || badVendor.FieldErrors["vendor"] != messages.ChipFieldErrorVendorInvalid {
		t.Fatalf("bogus vendor = %+v, want %s", badVendor, messages.ChipFieldErrorVendorInvalid)
	}
	missingArch := resolve(url.Values{"vendor": {"amd"}, "name": {"MI308X"}})
	if missingArch.Status != "invalid" || missingArch.FieldErrors["arch_id"] != messages.ChipFieldErrorArchIDRequired {
		t.Fatalf("MI308X without arch_id = %+v, want %s", missingArch, messages.ChipFieldErrorArchIDRequired)
	}

	// 7. Custom NVIDIA with valid CC returns exact literal key and expected fixture counts.
	valid := resolve(url.Values{"vendor": {"nvidia"}, "name": {"H800D"}, "cc": {"9.0"}})
	if valid.Status != "custom_valid" || valid.Chip == nil || valid.MatchPreview == nil {
		t.Fatalf("H800D with CC 9.0 = %+v", valid)
	}
	if valid.Chip.CC != "9" || valid.Chip.Key != "v1~nvidia~aDgwMGQ~9~" {
		t.Fatalf("unexpected resolved chip identity: %+v", valid.Chip)
	}
	if valid.MatchPreview.Models != 2 || valid.MatchPreview.Deployable != 3 {
		t.Fatalf("H800D CC 9.0 preview = %+v, want 2 models / 3 specs", valid.MatchPreview)
	}

	// 8. Quadro P800 under NVIDIA resolves cleanly as custom_valid (not shadowed by Kunlunxin P800).
	quadro := resolve(url.Values{"vendor": {"nvidia"}, "name": {"Quadro P800"}, "cc": {"6.1"}})
	if quadro.Status != "custom_valid" || quadro.Chip == nil || quadro.Chip.Vendor != accelerator.VendorNVIDIA || quadro.Chip.DisplayName != "P800" {
		t.Fatalf("Quadro P800 under nvidia = %+v, want custom_valid with DisplayName=P800", quadro)
	}
}

func TestResolveTemplateChipPropagatesStoreErrorAs500(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "chip_resolve_closed"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	h := &apiHandlers{d: Deps{Store: st}}

	// Input validation runs before touching the DB, so invalid / vendor_required
	// requests still return 200 even when the store is unavailable.
	for _, query := range []string{
		"name=FutureX-999",
		"vendor=nvidia&name=H800D",
		"vendor=nvidia&name=H800D&cc=99",
	} {
		rec := httptest.NewRecorder()
		h.resolveTemplateChip(rec, httptest.NewRequest(http.MethodGet, "/api/v1/inference-templates/chips/resolve?"+query, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("validation-before-DB (%s) status=%d body=%s, want 200", query, rec.Code, rec.Body.String())
		}
	}

	// Valid requests that need detected GPUs / catalog rows propagate store errors as 500.
	rec := httptest.NewRecorder()
	h.resolveTemplateChip(rec, httptest.NewRequest(http.MethodGet, "/api/v1/inference-templates/chips/resolve?vendor=nvidia&name=H800D&cc=9", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("closed store status=%d body=%s, want 500", rec.Code, rec.Body.String())
	}
}

func TestSummaryNormalizesHygonGPUName(t *testing.T) {
	h := chipResolveTestHandlers(t)
	// Passing "Hygon K100" must normalize to "K100" and match ^K100([ _-]?AI)?$.
	hygonRec := httptest.NewRecorder()
	h.summarizeInferenceTemplates(hygonRec, httptest.NewRequest(http.MethodGet, "/api/v1/inference-templates/summary?vendor=hygon&gpu=Hygon+K100", nil))
	if hygonRec.Code != http.StatusOK {
		t.Fatalf("hygon summary status=%d body=%s", hygonRec.Code, hygonRec.Body.String())
	}
	var hygonSum dto.InferenceTemplateSummary
	if err := json.Unmarshal(hygonRec.Body.Bytes(), &hygonSum); err != nil {
		t.Fatalf("decode hygon summary: %v", err)
	}
	if hygonSum.Models != 1 || hygonSum.Deployable != 1 {
		t.Fatalf("Hygon K100 normalized summary = %+v, want 1 model / 1 spec", hygonSum)
	}
}

func TestListTemplateChipsReturnsCanonicalKeysAndResolveServesVendorProfiles(t *testing.T) {
	rec := httptest.NewRecorder()
	(&apiHandlers{}).listTemplateChips(rec, httptest.NewRequest(http.MethodGet, "/api/v1/inference-templates/chips", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var items []dto.TemplateChip
	if err := unmarshalList(rec.Body.Bytes(), &items); err != nil {
		t.Fatalf("decode chips list: %v", err)
	}
	if len(items) == 0 {
		t.Fatal("expected non-empty chips list")
	}
	for _, item := range items {
		if item.Key == "" || item.DisplayName == "" {
			t.Fatalf("catalog chip missing key/display_name: %+v", item)
		}
	}

	profRec := httptest.NewRecorder()
	(&apiHandlers{}).resolveTemplateChip(profRec, httptest.NewRequest(http.MethodGet, "/api/v1/inference-templates/chips/resolve", nil))
	if profRec.Code != http.StatusOK {
		t.Fatalf("profiles status=%d body=%s", profRec.Code, profRec.Body.String())
	}
	var profOut dto.TemplateChipResolution
	if err := json.Unmarshal(profRec.Body.Bytes(), &profOut); err != nil {
		t.Fatalf("decode profiles: %v", err)
	}
	if profOut.Status != "profiles" || len(profOut.VendorProfiles) == 0 {
		t.Fatalf("unexpected profiles response: %+v", profOut)
	}
}

func TestResolveTemplateChipRouteContractAndLiteralWireJSON(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })

	// 1. Unauthenticated request is rejected with 401.
	if rec := rig.do("", http.MethodGet, "/api/v1/inference-templates/chips/resolve", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET status=%d body=%s, want 401", rec.Code, rec.Body.String())
	}

	// 2. Wrong HTTP method is rejected with 405.
	if rec := rig.do(rig.session, http.MethodPost, "/api/v1/inference-templates/chips/resolve", `{}`); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status=%d body=%s, want 405", rec.Code, rec.Body.String())
	}

	// 3. Literal wire JSON + round-trip check for invalid field_errors.
	invRec := rig.do(rig.session, http.MethodGet, "/api/v1/inference-templates/chips/resolve?vendor=nvidia&name=H800D&cc=99", "")
	if invRec.Code != http.StatusOK {
		t.Fatalf("invalid cc status=%d body=%s", invRec.Code, invRec.Body.String())
	}
	wantInvalid := `{"status":"invalid","field_errors":{"cc":"CC_INVALID"}}`
	if got := strings.TrimSpace(invRec.Body.String()); got != wantInvalid {
		t.Fatalf("invalid wire JSON = %s, want %s", got, wantInvalid)
	}
	var roundTrip dto.TemplateChipResolution
	if err := json.Unmarshal([]byte(wantInvalid), &roundTrip); err != nil {
		t.Fatalf("unmarshal invalid wire JSON: %v", err)
	}
	reencoded, err := json.Marshal(roundTrip)
	if err != nil || string(reencoded) != wantInvalid {
		t.Fatalf("round-trip invalid JSON = %s (%v), want %s", string(reencoded), err, wantInvalid)
	}

	// 4. Literal wire JSON + round-trip check for custom_valid with pinned literal ChipKey.
	okRec := rig.do(rig.session, http.MethodGet, "/api/v1/inference-templates/chips/resolve?vendor=nvidia&name=H800D&cc=9.0", "")
	if okRec.Code != http.StatusOK {
		t.Fatalf("custom_valid status=%d body=%s", okRec.Code, okRec.Body.String())
	}
	wantValid := `{"status":"custom_valid","chip":{"key":"v1~nvidia~aDgwMGQ~9~","vendor":"nvidia","name":"H800D","display_name":"H800D","cc":"9","architecture":"Hopper"},"match_preview":{"models":0,"deployable":0}}`
	if got := strings.TrimSpace(okRec.Body.String()); got != wantValid {
		t.Fatalf("custom_valid wire JSON = %s, want %s", got, wantValid)
	}
	var validRoundTrip dto.TemplateChipResolution
	if err := json.Unmarshal([]byte(wantValid), &validRoundTrip); err != nil {
		t.Fatalf("unmarshal custom_valid wire JSON: %v", err)
	}
	reencodedValid, err := json.Marshal(validRoundTrip)
	if err != nil || string(reencodedValid) != wantValid {
		t.Fatalf("round-trip custom_valid JSON = %s (%v), want %s", string(reencodedValid), err, wantValid)
	}
}
