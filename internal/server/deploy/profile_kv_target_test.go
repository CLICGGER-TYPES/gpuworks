package deploy

import (
	"errors"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// GWKS-546 (reopened): the engine's own KV offload tiers are a backend row
// with a vendor list like any other (kvbackend.Native), and a launch that
// states them on a vendor outside it is refused
// (KV_OFFLOAD_BACKEND_UNSUPPORTED_ON_TARGET). The profile of that target
// went on publishing their keys, so the deploy form offered the memory and
// disk tiers on Ascend and every value entered there was refused. A target's
// profile now publishes the tier keys exactly where the launch gate lets
// them through, and the backend selector lists exactly the backends
// kv_backends does, or is not published when there is none.
func TestTargetProfilePublishesKVKeysWhereTheLaunchGateAllowsThem(t *testing.T) {
	tierKeys := []string{"kv_offloading_size", "kv_disk_offload", "shared_kv_dir", "kv_offload_read_threads", "kv_offload_write_threads", "kv_disk_limit_gib"}
	for _, vendor := range append([]string{""}, accelerator.KnownVendors()...) {
		t.Run("vllm/"+vendor, func(t *testing.T) {
			profile, err := ProfileForTarget(EngineVLLM, vendor)
			if err != nil {
				t.Fatal(err)
			}
			gate := validateKVBackendTarget(EngineVLLM, requestedTopology{nodes: 1}, Params{Vendor: vendor, Quick: LaunchConfig{KVOffloadingSize: 8}})
			allowed := gate == nil
			specs := map[string]ParamDefinition{}
			for _, spec := range profile.ParamDefinitions {
				specs[spec.Key] = spec
			}
			for _, key := range tierKeys {
				_, inSpecs := specs[key]
				_, inDict := profile.ParamDict[key]
				inForm := slices.Contains(profile.QuickFormKeys, key)
				if inSpecs != allowed || inForm != allowed || (inDict && !allowed) {
					t.Errorf("%s: param_specs=%v quick_form_keys=%v param_dict=%v, want published=%v (launch gate: %v)", key, inSpecs, inForm, inDict, allowed, gate)
				}
			}
			selector, published := specs[paramKVOffloadBackend]
			var listed []string
			for _, backend := range profile.KVBackends {
				listed = append(listed, backend.ID)
			}
			if published != (len(listed) > 0) || !slices.Equal(selector.Enum, listed) || len(selector.Options) != len(listed) {
				t.Errorf("selector published=%v enum=%v, kv_backends=%v", published, selector.Enum, listed)
			}
			// Nothing else left the profile.
			if _, ok := specs["max_model_len"]; !ok || !slices.Contains(profile.QuickFormKeys, "max_model_len") {
				t.Error("an unrelated key left the profile")
			}
		})
	}
	// The vendors the reopened ticket names, stated outright.
	for vendor, want := range map[string]bool{"ascend": false, "nvidia": true, "hygon": true} {
		profile, _ := ProfileForTarget(EngineVLLM, vendor)
		if got := slices.Contains(profile.QuickFormKeys, "kv_offloading_size"); got != want {
			t.Errorf("%s: kv_offloading_size published = %v, want %v", vendor, got, want)
		}
	}
	// A vendor string the platform does not recognise is not "no target
	// yet": the gate refuses the tiers there, so the profile publishes none
	// of them and lists no backend, by the same predicate (kvBackendRunsOn).
	for _, vendor := range []string{"voodoo", " voodoo "} {
		profile, err := ProfileForTarget(EngineVLLM, vendor)
		if err != nil {
			t.Fatal(err)
		}
		gate := validateKVBackendTarget(EngineVLLM, requestedTopology{nodes: 1}, Params{Vendor: vendor, Quick: LaunchConfig{KVOffloadingSize: 8}})
		published := slices.Contains(profile.QuickFormKeys, "kv_offloading_size")
		if gate == nil || published || len(profile.KVBackends) != 0 {
			t.Errorf("vendor %q: gate=%v, tier key published=%v, kv_backends=%v; want refused, unpublished, none", vendor, gate, published, profile.KVBackends)
		}
		// The refusal names the vendor as the request stated it: the
		// platform has no brand for a vendor it does not recognise.
		var product *messages.ProductError
		if !errors.As(gate, &product) || product.Code() != messages.ErrorKVOffloadBackendUnsupportedOnTarget ||
			product.Params()["vendor"] != "voodoo" || product.Params()["backend"] != "native" ||
			gate.Error() != "KV offload backend native does not run on voodoo" {
			t.Errorf("vendor %q: refusal = %v, params %v", vendor, gate, product.Params())
		}
	}
	// Blank is no target yet, for the gate and the profile alike.
	blank, _ := ProfileForTarget(EngineVLLM, "  ")
	if gate := validateKVBackendTarget(EngineVLLM, requestedTopology{nodes: 1}, Params{Vendor: "  ", Quick: LaunchConfig{KVOffloadingSize: 8}}); gate != nil || !slices.Contains(blank.QuickFormKeys, "kv_offloading_size") || len(blank.KVBackends) == 0 {
		t.Errorf("a blank vendor: gate=%v, profile keys published=%v", gate, slices.Contains(blank.QuickFormKeys, "kv_offloading_size"))
	}
	// The dictionary itself is not narrowed: the request without a target and
	// the next target's profile still carry every key.
	any, _ := ProfileForEngine(EngineVLLM)
	if !slices.Contains(any.QuickFormKeys, "kv_offloading_size") {
		t.Fatal("narrowing a target's profile changed the engine's")
	}
	// An engine with no backend rows keeps its dictionary on every target.
	base, _ := ProfileForEngine(EngineSGLang)
	target, _ := ProfileForTarget(EngineSGLang, "ascend")
	if len(target.ParamDefinitions) != len(base.ParamDefinitions) || !slices.Equal(target.QuickFormKeys, base.QuickFormKeys) {
		t.Fatal("SGLang's Ascend profile lost parameters")
	}
}
