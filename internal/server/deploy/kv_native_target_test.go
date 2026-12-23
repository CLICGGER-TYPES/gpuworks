package deploy

import (
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/kvbackend"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestNativeKVOffloadRejectsAscendBeforeLaunching(t *testing.T) {
	for _, q := range []LaunchConfig{{KVOffloadingSize: 2}, {KVDiskOffload: true}, {KVOffloadingSize: 2, KVDiskOffload: true}} {
		wantCode(t, validateKVBackendTarget(EngineVLLM, requestedTopology{nodes: 1}, Params{Vendor: "ascend", Quick: q}), messages.ErrorKVOffloadBackendUnsupportedOnTarget)
		for _, vendor := range []string{"nvidia", ""} {
			if err := validateKVBackendTarget(EngineVLLM, requestedTopology{nodes: 1}, Params{Vendor: vendor, Quick: q}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := validateKVBackendTarget(EngineVLLM, requestedTopology{nodes: 1}, Params{Vendor: "ascend"}); err != nil {
		t.Fatal(err)
	}
}

func TestNativeKVOffloadRecognizesEffectiveArguments(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{"cpu", []string{"--kv-offloading-size", "2"}, true},
		{"underscore", []string{"--kv_offloading_size=2"}, true},
		{"disabled", []string{"--kv-offloading-size", "0"}, false},
		{"last disabled", []string{"--kv-offloading-size=2", "--kv-offloading-size=0"}, false},
		{"disk", []string{"--kv-transfer-config", `{"kv_connector":"OffloadingConnector"}`}, true},
		{"pd only", []string{"--kv-transfer-config", `{"kv_connector":"NixlConnector"}`}, false},
		{"combined", []string{"--kv-transfer-config", `{"kv_connector":"MultiConnector","kv_connector_extra_config":{"connectors":[{"kv_connector":"NixlConnector"},{"kv_connector":"OffloadingConnector"}]}}`}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := nativeKVOffloadInArgs(tc.args); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestNativeKVOffloadResolveChecksBothValidationModes(t *testing.T) {
	for _, mode := range []TargetValidationMode{ValidateTargetCapabilities, ValidateAssignedTarget} {
		_, err := resolveKVTest(kvTestParams(LaunchConfig{KVOffloadingSize: 2}, "ascend"), mode)
		wantCode(t, err, messages.ErrorKVOffloadBackendUnsupportedOnTarget)
		p := kvTestParams(LaunchConfig{KVOffloadingSize: 2}, "ascend")
		p.ExtraArgs = []string{"--kv-offloading-size=0"}
		if _, err := resolveKVTest(p, mode); err != nil {
			t.Fatalf("disabled final offload must be allowed: %v", err)
		}
	}
}

func TestNativeKVOffloadImageOptInIsOnlyForStandaloneMemory(t *testing.T) {
	const cpu = `{"kv_connector":"OffloadingConnector","kv_role":"kv_both","kv_connector_extra_config":{"spec_name":"CPUOffloadingSpec","cpu_bytes_to_use":1024}}`
	const disk = `{"kv_connector":"OffloadingConnector","kv_connector_extra_config":{"spec_name":"TieringOffloadingSpec","cpu_bytes_to_use":1024}}`
	const multi = `{"kv_connector":"MultiConnector","kv_connector_extra_config":{"connectors":[{"kv_connector":"NixlConnector"},` + cpu + `]}}`
	const custom = `{"kv_connector":"OffloadingConnector","kv_role":"kv_both","kv_connector_extra_config":{"spec_name":"CustomSpec","cpu_bytes_to_use":1024}}`
	const missingCapacity = `{"kv_connector":"OffloadingConnector","kv_role":"kv_both"}`
	const customModule = `{"kv_connector":"OffloadingConnector","kv_role":"kv_both","kv_connector_extra_config":{"spec_name":"CPUOffloadingSpec","spec_module_path":"example.custom","cpu_bytes_to_use":1024}}`
	declared := ImageKVOffload{Image: "registry.example/engine:verified", Vendor: "ascend", Engine: EngineVLLM, MemoryTier: "supported", DiskTier: "supported"}
	memory := LaunchConfig{KVOffloadingSize: 8}
	for _, tc := range []struct {
		name            string
		quick           LaunchConfig
		template, extra []string
		allow           bool
	}{
		{"quick", memory, nil, nil, true},
		{"template", LaunchConfig{}, []string{"--kv_offloading_size=8"}, nil, true},
		{"extra", LaunchConfig{}, nil, []string{"--kv-offloading-size", "8"}, true},
		{"raw CPU", LaunchConfig{}, nil, []string{"--kv-transfer-config", cpu}, true},
		{"disk", LaunchConfig{KVOffloadingSize: 8, KVDiskOffload: true, SharedKVDir: "/kv-cache"}, nil, nil, false},
		{"disk wins", LaunchConfig{}, []string{"--kv-transfer-config", cpu}, []string{"--kv_transfer_config=" + disk}, false},
		{"combined", LaunchConfig{}, nil, []string{"--kv-transfer-config", multi}, false},
		{"missing capacity", LaunchConfig{}, nil, []string{"--kv-transfer-config", missingCapacity}, false},
		{"custom module", LaunchConfig{}, nil, []string{"--kv-transfer-config", customModule}, false},
		{"custom spec", LaunchConfig{}, nil, []string{"--kv-transfer-config", custom}, false},
		{"external", LaunchConfig{KVOffloadBackend: "lmcache"}, nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []TargetValidationMode{ValidateTargetCapabilities, ValidateAssignedTarget} {
				p := kvTestParams(tc.quick, "ascend")
				p.ImageKV, p.TemplateArgs, p.ExtraArgs = declared, tc.template, tc.extra
				_, err := resolveKVTest(p, mode)
				if !tc.allow {
					wantCode(t, err, messages.ErrorKVOffloadBackendUnsupportedOnTarget)
				} else if err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	for _, tc := range []struct {
		name   string
		change func(*Params)
	}{
		{"no framework", func(p *Params) { p.ImageKV.Vendor = "" }},
		{"wrong framework", func(p *Params) { p.ImageKV.Vendor = "hygon" }},
		{"wrong engine", func(p *Params) { p.ImageKV.Engine = EngineSGLang }},
		{"disk only", func(p *Params) { p.ImageKV.MemoryTier = "" }},
		{"unknown declaration", func(p *Params) { p.ImageKV.MemoryTier = "unknown" }},
		{"prefill", func(p *Params) {
			p.PD = &PDLaunch{Mode: "vllm-ascend-mooncake", Role: "prefill", SideChannelHost: "192.0.2.1", SideChannelPort: 30001}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := kvTestParams(memory, "ascend")
			p.ImageKV = declared
			tc.change(&p)
			_, err := resolveKVTest(p, ValidateAssignedTarget)
			wantCode(t, err, messages.ErrorKVOffloadBackendUnsupportedOnTarget)
		})
	}
	for _, mode := range []TargetValidationMode{ValidateTargetCapabilities, ValidateAssignedTarget} {
		p := kvTestParams(memory, "ascend")
		p.ImageKV = declared
		p.ImageKV.MemoryTier = "unsupported"
		_, err := resolveKVTest(p, mode)
		wantCode(t, err, messages.ErrorKVOffloadTierUnsupportedByImage)
		p.ImageKV.Vendor = "hygon"
		_, err = resolveKVTest(p, mode)
		wantCode(t, err, messages.ErrorKVOffloadBackendUnsupportedOnTarget)
	}
	p := kvTestParams(memory, "ascend")
	p.ImageKV = declared
	wantCode(t, ValidateTargetFeatures(EngineVLLM, ResolvedLaunch{Entrypoint: []string{"sh", "-c", "start"}}, p), messages.ErrorKVOffloadBackendUnsupportedOnTarget)
	p.ImageKV.NeedsHMAOff = true
	p.ExtraArgs = []string{hmaOnFlag}
	_, err := resolveKVTest(p, ValidateAssignedTarget)
	wantCode(t, err, messages.ErrorKVOffloadNeedsHMAOff)
}

// Move the image requirement to another vendor using only the registry.
// The profile and launch must both follow the row in either direction.
func TestNativeKVOffloadImagePolicyFollowsTheRegistry(t *testing.T) {
	withKVBackends(t)
	native, _ := kvBackends.registry.Resolve(EngineVLLM, "")
	native.Vendors = []string{"hygon"}
	native.ImageMemoryVendors = []string{"nvidia"}
	registry, err := kvbackend.New(native)
	if err != nil {
		t.Fatal(err)
	}
	kvBackends.registry = registry
	for _, vendor := range []string{"ascend", "nvidia"} {
		p := kvTestParams(LaunchConfig{KVOffloadingSize: 8}, vendor)
		p.ImageKV = ImageKVOffload{Image: "registry.example/fixture:memory", Engine: EngineVLLM, Vendor: vendor, MemoryTier: "supported"}
		profile, err := ProfileForTargetImage(EngineVLLM, vendor, p.ImageKV, false)
		if err != nil {
			t.Fatal(err)
		}
		_, err = resolveKVTest(p, ValidateAssignedTarget)
		want := vendor == "nvidia"
		if profile.ImageDependent != want || ProfilesDependOnImage(vendor, false) != want || ProfilesDependOnImage(vendor, true) {
			t.Errorf("%s: image lookup must follow the native row outside PD", vendor)
		}
		if (err == nil) != want || slices.Contains(profile.QuickFormKeys, paramKVOffloadingSize) != want {
			t.Errorf("%s: want memory=%v, launch=%v, keys=%v", vendor, want, err, profile.QuickFormKeys)
		}
	}
}
