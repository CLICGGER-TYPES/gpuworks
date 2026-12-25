package runtime

import (
	"maps"
	"testing"
)

// GrantedEnv writes the grant's off values for the keys the workload does
// not state; a key it states keeps its value, an empty one included (ADR
// 0129 decision 8). The workload's own map is never edited, and without off
// values it is returned as it is.
func TestGrantedEnvWritesOffValuesTheWorkloadDoesNotState(t *testing.T) {
	own := map[string]string{"NVIDIA_MOFED": "enabled", "NVIDIA_IMEX_CHANNELS": "", "HF_HOME": "/cache"}
	before := maps.Clone(own)
	spec := WorkloadSpec{Env: own, Grant: DeviceGrant{OffEnv: map[string]string{"NVIDIA_MOFED": "disabled", "NVIDIA_GDS": "disabled", "NVIDIA_IMEX_CHANNELS": "void"}}}
	want := map[string]string{"NVIDIA_MOFED": "enabled", "NVIDIA_IMEX_CHANNELS": "", "NVIDIA_GDS": "disabled", "HF_HOME": "/cache"}
	if got := spec.GrantedEnv(); !maps.Equal(got, want) {
		t.Fatalf("granted env %v, want %v", got, want)
	}
	if !maps.Equal(own, before) {
		t.Fatalf("the workload's own env was edited: %v", own)
	}
	if got := (WorkloadSpec{Env: own}).GrantedEnv(); !maps.Equal(got, own) {
		t.Fatalf("without off values: %v", got)
	}
	clone := spec.Grant.Clone()
	clone.OffEnv["NVIDIA_GDS"] = "enabled"
	if spec.Grant.OffEnv["NVIDIA_GDS"] != "disabled" {
		t.Fatal("a cloned grant shares its off values")
	}
}

// With no safe off value the grant carries an empty OffEnv; no empty
// platform-owned key is added, and an empty or whitespace-only key the workload
// states is dropped from the effective copy while the workload's own map stays
// intact (GWKS-965). An explicit non-empty value keeps its value.
func TestGrantedEnvDoesNotInventEmptyPlatformOffValues(t *testing.T) {
	own := map[string]string{
		"ASCEND_VISIBLE_DEVICES": "3,7",
		"ASCEND_VNPU_SPECS":      "",
		"ASCEND_RUNTIME_OPTIONS": " \t ",
		"HF_HOME":                "/cache",
		"UNRELATED_EMPTY":        "",
	}
	before := maps.Clone(own)
	spec := WorkloadSpec{Env: own, Grant: DeviceGrant{
		Vendor:       "ascend",
		RuntimeClass: "ascend",
		OffEnv:       map[string]string{},
	}}
	got := spec.GrantedEnv()
	want := map[string]string{
		"ASCEND_VISIBLE_DEVICES": "3,7",
		"HF_HOME":                "/cache",
		"UNRELATED_EMPTY":        "",
	}
	if !maps.Equal(got, want) {
		t.Fatalf("granted env = %v, want %v", got, want)
	}
	if !maps.Equal(own, before) {
		t.Fatalf("the workload's own env was edited: %v", own)
	}
	if _, ok := got["ASCEND_VNPU_SPECS"]; ok {
		t.Fatalf("an empty off value was invented: %v", got)
	}

	withoutKey := WorkloadSpec{Env: map[string]string{"ASCEND_VISIBLE_DEVICES": "3,7"}, Grant: DeviceGrant{Vendor: "ascend", RuntimeClass: "ascend"}}
	if got := withoutKey.GrantedEnv(); !maps.Equal(got, withoutKey.Env) {
		t.Fatalf("ordinary Ascend env = %v, want %v", got, withoutKey.Env)
	}

	explicit := WorkloadSpec{Env: map[string]string{
		"ASCEND_VNPU_SPECS":      "vir02",
		"ASCEND_RUNTIME_OPTIONS": "NODRV",
		"UNRELATED_EMPTY":        "",
	}, Grant: DeviceGrant{Vendor: "ascend", RuntimeClass: "ascend", OffEnv: map[string]string{}}}
	if got, want := explicit.GrantedEnv(), explicit.Env; !maps.Equal(got, want) {
		t.Fatalf("explicit platform env = %v, want %v", got, want)
	}
}
