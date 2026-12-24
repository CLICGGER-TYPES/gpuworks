package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestTemplateMatchingScopesPrivatePlansToTheCaller(t *testing.T) {
	h, st, _ := templateAnswersFixture(t, flatAPIFixture("acme/public", "fp8"))
	const key = "mine/private"
	if err := st.ImportUserInferenceCatalog([]store.InferenceModel{flatAPIFixture(key, "fp8")}, false); err != nil {
		t.Fatal(err)
	}
	model, err := st.InferenceModelByModelID(key)
	if err != nil {
		t.Fatal(err)
	}
	origin := store.PrivateOrigin{TenantID: 1, OwnerAccountID: 7, PrivateID: model.Specs[0].ID}
	if err := st.DB().Create(&origin).Error; err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		tenant, account uint
		want            int64
	}{
		{1, 7, 2}, // the public template and the caller's own copy
		{1, 8, 1},
		{2, 7, 1},
	} {
		claims := auth.Claims{TenantID: tc.tenant, UserID: tc.account, Role: "user"}
		rec := templateGet(h.resolveTemplateChip, "name=H20&vendor=nvidia", claims)
		var chip dto.TemplateChipResolution
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &chip) != nil || chip.MatchPreview == nil ||
			chip.MatchPreview.Models != tc.want || chip.MatchPreview.Deployable != tc.want {
			t.Fatalf("chip preview %+v: %d %s", tc, rec.Code, rec.Body)
		}
		rec = templateGet(h.summarizeInferenceTemplates, "gpu=H20&vendor=nvidia&cc=9.0", claims)
		var summary dto.InferenceTemplateSummary
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &summary) != nil ||
			summary.Models != tc.want || summary.Deployable != tc.want {
			t.Fatalf("summary %+v: %d %s", tc, rec.Code, rec.Body)
		}
		rec = templateGet(h.listInferenceTemplateIndex, "related_to="+key+"&engine=vllm", claims)
		var index dto.InferenceTemplateIndex
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &index) != nil || int64(len(index.Items)) != tc.want-1 {
			t.Fatalf("related plans %+v: %d %s", tc, rec.Code, rec.Body)
		}
	}
}

func TestRelatedTemplateIndexUsesOnlyVisibleEligibleCards(t *testing.T) {
	h, st, _ := templateAnswersFixture(t, flatAPIFixture("acme/base", "fp8"))
	check := func(claims auth.Claims, wantKnown bool) {
		t.Helper()
		rec := templateGet(h.listInferenceTemplateIndex, "related_to=acme/base&engine=vllm", claims)
		var index dto.InferenceTemplateIndex
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &index) != nil || len(index.Items) != 1 ||
			len(index.Items[0].Profiles) != 1 || len(index.Hardware) != 0 {
			t.Fatalf("related index: %d %s", rec.Code, rec.Body)
		}
		match := index.Items[0].Profiles[0].DetectedCompatible
		if (match != nil) != wantKnown || (match != nil && !*match) {
			t.Fatalf("want known match %t: %s", wantKnown, rec.Body)
		}
	}
	card := store.GPU{Name: "NVIDIA H100", Vendor: "nvidia", ComputeCapability: "9.0"}
	templateNode(t, st, "offline", store.NodeStateOffline, card)
	check(templateMember, false)
	templateNode(t, st, "online", store.NodeStateOnline, card)
	check(templateMember, true)
	outsider := templateMember
	outsider.TenantID++
	check(outsider, false)
}

func TestRelatedTemplateIndexFollowsNativeClones(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "related-index"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	model := flatAPIFixture("acme/base", "fp8")
	model.Specs = append(model.Specs, flatAPIFixture("acme/base", "int8").Specs[0])
	model.ContextLength = 1048576
	model.Specs[0].Args = `["--max-model-len","32768"]`
	model.Specs[1].Args = `["--context-length=8192"]`
	if err := st.ReconcileInferenceCatalog([]store.InferenceModel{model, flatAPIFixture("acme/base-plus", "fp8")}); err != nil {
		t.Fatal(err)
	}
	h := &apiHandlers{d: Deps{Store: st}}
	for _, body := range []string{
		`{"source_model_id":"acme/base","model_id":"mine/first","spec_source":"upstream","spec_name":"fp8"}`,
		`{"source_model_id":"mine/first","model_id":"mine/second"}`,
	} {
		rec := httptest.NewRecorder()
		h.cloneInferenceTemplate(rec, httptest.NewRequest("POST", "/clone", strings.NewReader(body)))
		if rec.Code != 201 {
			t.Fatalf("clone: %d %s", rec.Code, rec.Body)
		}
	}
	edit := flatAPIFixture("mine/second", "fp8")
	if err := st.ImportUserInferenceCatalog([]store.InferenceModel{edit}, true); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"acme/base", "mine/first", "mine/second"} {
		rec := httptest.NewRecorder()
		h.listInferenceTemplateIndex(rec, httptest.NewRequest("GET", "/index?related_to="+id, nil))
		var index dto.InferenceTemplateIndex
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &index) != nil || index.ModelKey != "acme/base" ||
			len(index.Items) != 3 || index.Items[0].ModelID != "acme/base" || len(index.Items[0].Profiles) != 2 ||
			len(index.Items[0].Profiles[0].WeightSources) != 1 || index.Items[2].ModelID != "mine/second" {
			t.Fatalf("related to %s: %d %s", id, rec.Code, rec.Body)
		}
		limits := map[string]int64{}
		for _, profile := range index.Items[0].Profiles {
			limits[profile.Name] = profile.ContextLength
		}
		if limits["fp8"] != 32768 || limits["int8"] != 8192 {
			t.Fatalf("plan-specific context: %v", limits)
		}
	}
	for _, raw := range []string{"related_to=", "related_to=../test", "related_to=a&related_to=b"} {
		rec := httptest.NewRecorder()
		h.listInferenceTemplateIndex(rec, httptest.NewRequest("GET", "/index?"+raw, nil))
		if rec.Code != 400 {
			t.Fatal(raw, rec.Code)
		}
	}
}
