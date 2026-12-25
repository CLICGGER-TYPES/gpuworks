package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/deploy"
)

// GWKS-546 (reopened): GET /engines for an Ascend target went on publishing
// vLLM's KV offload tier keys and the backend selector, so the deploy form
// offered a memory and a disk tier whose every value the create refused
// (KV_OFFLOAD_BACKEND_UNSUPPORTED_ON_TARGET, backend native). The wire for
// an Ascend target carries none of them; an NVIDIA target and a request
// without a target carry them all.
func TestEnginesPublishKVOffloadKeysOnlyForTargetsThatRunThem(t *testing.T) {
	h := &apiHandlers{}
	keys := []string{"kv_offloading_size", "kv_disk_offload", "shared_kv_dir", "kv_disk_limit_gib", "kv_offload_read_threads", "kv_offload_write_threads", "kv_offload_backend"}
	for query, published := range map[string]bool{"?target_vendor=ascend": false, "?target_vendor=nvidia": true, "": true} {
		rec := httptest.NewRecorder()
		h.engines(rec, httptest.NewRequest(http.MethodGet, "/api/v1/engines"+query, nil))
		var list struct {
			Items []struct {
				Name          string            `json:"name"`
				QuickFormKeys []string          `json:"quick_form_keys"`
				ParamDict     map[string]string `json:"param_dict"`
				ParamSpecs    []struct {
					Key  string   `json:"key"`
					Enum []string `json:"enum"`
				} `json:"param_specs"`
				KVBackends []struct {
					ID string `json:"id"`
				} `json:"kv_backends"`
			} `json:"items"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &list) != nil {
			t.Fatalf("engines%s = %d %s", query, rec.Code, rec.Body.String())
		}
		found := false
		for _, profile := range list.Items {
			if profile.Name != "vllm" {
				continue
			}
			found = true
			specs := map[string][]string{}
			for _, spec := range profile.ParamSpecs {
				specs[spec.Key] = spec.Enum
			}
			for _, key := range keys {
				_, inSpecs := specs[key]
				// The backend selector is not a form key of its own: the
				// form renders kv_backends.
				inForm := slices.Contains(profile.QuickFormKeys, key) || key == "kv_offload_backend" && published
				if inSpecs != published || inForm != published {
					t.Errorf("engines%s: %s in param_specs=%v, quick_form_keys=%v, want %v", query, key, inSpecs, inForm, published)
				}
				if _, inDict := profile.ParamDict[key]; inDict && !published {
					t.Errorf("engines%s: param_dict still maps %s", query, key)
				}
			}
			if (len(profile.KVBackends) > 0) != published {
				t.Errorf("engines%s: kv_backends = %v", query, profile.KVBackends)
			}
			if published && !slices.Equal(specs["kv_offload_backend"], []string{"lmcache"}) {
				t.Errorf("engines%s: selector enum = %v", query, specs["kv_offload_backend"])
			}
			if _, ok := specs["max_model_len"]; !ok {
				t.Errorf("engines%s: an unrelated parameter left the profile", query)
			}
		}
		if !found {
			t.Fatalf("engines%s lists no vLLM profile", query)
		}
	}
}

// The dictionary itself is available to every signed-in caller (ADR 0101).
// Only a lookup that reads the image catalog needs images.read.
func TestEnginesKVImageLookupRequiresCatalogRead(t *testing.T) {
	h := &apiHandlers{}
	claims := auth.Claims{UserID: 7, Role: "user", TenantID: auth.DefaultTenantID,
		Restrictions: auth.NewActionRestrictions([]auth.RestrictionRow{
			{TenantID: auth.DefaultTenantID, UserID: 7, Allow: []string{"deployments.create"}},
		})}
	for _, tc := range []struct {
		query     string
		want      int
		dependent bool
	}{
		{"target_vendor=ascend", http.StatusOK, true},
		{"target_vendor=ascend&image=runner", http.StatusForbidden, false},
		{"target_vendor=ascend&image=runner&pd=true", http.StatusOK, false},
		{"target_vendor=nvidia&image=runner", http.StatusOK, false},
		{"image=runner", http.StatusOK, false},
	} {
		req := requestAs(http.MethodGet, claims)
		req.URL.Path, req.URL.RawQuery = "/api/v1/engines", tc.query
		rec := httptest.NewRecorder()
		h.engines(rec, req)
		var response struct {
			Items  []deploy.Profile `json:"items"`
			Code   string           `json:"code"`
			Params map[string]any   `json:"params"`
		}
		if rec.Code != tc.want || json.Unmarshal(rec.Body.Bytes(), &response) != nil {
			t.Errorf("%s: status=%d, want %d", tc.query, rec.Code, tc.want)
			continue
		}
		if tc.want == http.StatusForbidden {
			if response.Code != "ACTION_NOT_ALLOWED" || response.Params["action"] != "images.read" || len(response.Items) != 0 {
				t.Errorf("unexpected refusal %s", rec.Body)
			}
			continue
		}
		if !slices.ContainsFunc(response.Items, func(item deploy.Profile) bool { return item.Name == "vllm" }) {
			t.Fatal("missing vLLM profile")
		}
		for _, profile := range response.Items {
			if profile.ImageDependent != (tc.dependent && profile.Name == "vllm") {
				t.Errorf("%s: %s image_dependent=%v", tc.query, profile.Name, profile.ImageDependent)
			}
		}
	}
}
