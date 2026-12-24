//go:build linux && dqlite

package app

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// manifestMaterialClasses is the fixed class list a trust-root manifest carries.
var manifestMaterialClasses = materials.ManifestClasses

// installMarketRelease commits the rows of a marketplace release whose
// original file has the stored digest sha.
func installMarketRelease(t *testing.T, st *store.Store, plan, sha string) store.CommunityRelease {
	t.Helper()
	release, _, err := st.StoreCommunitySpec(store.VerifiedCommunitySpec{
		HubID: "flitai", PlanID: plan, ReleaseID: plan + "-r1", Version: "1.0.0", PublisherID: "author", PublisherKind: "individual",
		ManifestSHA: "manifest-" + plan, ReceivedFileSHA: sha, Manifest: []byte("signed"),
		Model: store.InferenceModel{ModelID: "org/market", Source: "user", Specs: []store.InferenceSpecRow{
			{Name: "spec", Source: "user", Engine: "vllm", Quantization: "bf16", Image: "market:v1", WeightSources: "[]", GPUs: `{"vendor":"nvidia"}`},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return release
}
