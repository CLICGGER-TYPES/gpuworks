package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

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
