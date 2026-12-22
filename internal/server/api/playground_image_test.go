package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestPlaygroundStreamOptionFollowsServingImageAcrossEdits(t *testing.T) {
	const replacement = "gpuworks/gpuworks-runner:cuda13.0-vllm0.34.0-r1"
	for _, tc := range []struct {
		name    string
		restore bool
	}{{"deferred-restart", false}, {"restore-original", true}} {
		t.Run(tc.name, func(t *testing.T) {
			key := "stream-" + tc.name
			st, h, fixture := patchedSpecFixture(t, key)
			fixture.Specs[0].APIContract = `{"chat_continuous_usage_stats":false,"operations":[{"type":"openai.chat"}]}`
			if err := st.ReconcileInferenceCatalog([]store.InferenceModel{fixture}); err != nil {
				t.Fatal(err)
			}
			template, err := st.InferenceModelByModelID(fixture.ModelID)
			if err != nil {
				t.Fatal(err)
			}
			original := fixture.Specs[0].Image
			body := map[string]any{"template_id": template.ID, "template_spec_name": "patched", "node_uuid": key + "-node", "served_name": key}
			target := replacement
			if tc.restore {
				body["image"] = replacement
				target = original
			}
			dep := createTemplateDeployment(t, h, body)
			addReplica := func(id, image string) {
				t.Helper()
				_, err := st.CreateInstance(&store.Instance{UUID: id, NodeID: nodeIDOf(t, st, key+"-node"), DeploymentID: dep.ID, State: proto.InstRunning, APIPort: 31234, Image: image})
				if err != nil {
					t.Fatal(err)
				}
			}
			check := func(want ...string) {
				t.Helper()
				rec := httptest.NewRecorder()
				h.playgroundModels(rec, asDeploymentCaller(httptest.NewRequest(http.MethodGet, "/api/v1/playground/models", nil)))
				var catalog dto.PlaygroundCatalog
				if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &catalog) != nil || len(catalog.Models) != 1 {
					t.Fatalf("catalog %d: %s", rec.Code, rec.Body.String())
				}
				if got := catalog.Models[0].UnsupportedStreamOptions; !slices.Equal(got, want) {
					t.Errorf("unsupported stream options = %v, want %v", got, want)
				}
			}
			if tc.restore {
				addReplica("new", replacement)
				check()
			} else {
				addReplica("original", original)
				check(playgroundContinuousUsageOption)
			}
			draft, _ := getDraft(t, h, dep.ID)
			edit := draft.Deployment
			edit.Image = target
			status, msg := putEdit(t, h, dep.ID, dto.DeploymentEditRequest{Deployment: edit, BaseRevision: draft.Revision, Apply: "none"}, false)
			if status != http.StatusOK {
				t.Fatalf("edit %d: %s", status, msg)
			}
			if tc.restore {
				check()
				addReplica("original", original)
			} else {
				check(playgroundContinuousUsageOption)
				addReplica("new", replacement)
			}
			check(playgroundContinuousUsageOption) // Both generations can take requests.
			if err := st.DB().Model(&store.Instance{}).Where("uuid = ?", "original").Update("state", proto.InstFailed).Error; err != nil {
				t.Fatal(err)
			}
			check()
		})
	}
}

func TestPlaygroundStreamOptionIntersectsSharedServedNameDeployments(t *testing.T) {
	const replacement = "gpuworks/gpuworks-runner:cuda13.0-vllm0.34.0-r1"
	for _, tc := range []struct {
		name          string
		restricted1st bool
	}{
		{"restricted-first", true},
		{"unrestricted-first", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := "shared-" + tc.name
			st, h, fixture := patchedSpecFixture(t, key)
			fixture.Specs[0].APIContract = `{"chat_continuous_usage_stats":false,"operations":[{"type":"openai.chat"}]}`
			if err := st.ReconcileInferenceCatalog([]store.InferenceModel{fixture}); err != nil {
				t.Fatal(err)
			}
			template, err := st.InferenceModelByModelID(fixture.ModelID)
			if err != nil {
				t.Fatal(err)
			}
			restrictedImg := fixture.Specs[0].Image
			createOne := func(suffix, img string) {
				t.Helper()
				dep := createTemplateDeployment(t, h, map[string]any{
					"name": key + "-" + suffix, "served_name": key + "-" + suffix,
					"template_id": template.ID, "template_spec_name": "patched",
					"node_uuid": key + "-node", "image": img,
				})
				if err := st.DB().Model(&store.Deployment{}).Where("id = ?", dep.ID).Update("served_name", key).Error; err != nil {
					t.Fatal(err)
				}
				if _, err := st.CreateInstance(&store.Instance{
					UUID: key + "-" + suffix + "-inst", NodeID: nodeIDOf(t, st, key+"-node"),
					DeploymentID: dep.ID, State: proto.InstRunning, APIPort: 31234, Image: img,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.restricted1st {
				createOne("restricted", restrictedImg)
				createOne("unrestricted", replacement)
			} else {
				createOne("unrestricted", replacement)
				createOne("restricted", restrictedImg)
			}
			rec := httptest.NewRecorder()
			h.playgroundModels(rec, asDeploymentCaller(httptest.NewRequest(http.MethodGet, "/api/v1/playground/models", nil)))
			var catalog dto.PlaygroundCatalog
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &catalog) != nil || len(catalog.Models) != 1 {
				t.Fatalf("catalog %d: %s", rec.Code, rec.Body.String())
			}
			want := []string{playgroundContinuousUsageOption}
			if got := catalog.Models[0].UnsupportedStreamOptions; !slices.Equal(got, want) {
				t.Fatalf("order=%s unsupported_stream_options = %v, want %v", tc.name, got, want)
			}
		})
	}
}
