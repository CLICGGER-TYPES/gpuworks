package proto

import (
	"encoding/json"
	"testing"
)

// A launch without limits is written exactly as before the field existed,
// so stored snapshots and the desired state an older agent reads do not
// change for deployments that state none.
func TestLaunchWithoutResourceLimitsKeepsItsWireForm(t *testing.T) {
	raw, err := json.Marshal(ResolvedLaunch{Argv: []string{"serve"}, ModelMount: "/model"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(raw), `{"argv":["serve"],"env_layers":{},"model_mount":"/model"}`; got != want {
		t.Fatalf("wire = %s, want %s", got, want)
	}
}

// The limits and the layer each came from travel under fixed keys, and a
// resource left without a limit is omitted rather than written as zero.
func TestLaunchResourceLimitsWireForm(t *testing.T) {
	launch := ResolvedLaunch{Argv: []string{}, ModelMount: "/model", Resources: &ContainerResources{
		MemoryBytes: 64 << 30, MemorySource: ContainerResourceSourceTemplate, CPUSource: ContainerResourceSourceNone,
	}}
	raw, err := json.Marshal(launch)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"argv":[],"env_layers":{},"resources":{"memory_bytes":68719476736,"cpu_source":"none","memory_source":"template"},"model_mount":"/model"}`
	if string(raw) != want {
		t.Fatalf("wire = %s, want %s", raw, want)
	}
	var back ResolvedLaunch
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Resources == nil || *back.Resources != *launch.Resources {
		t.Fatalf("round trip = %+v", back.Resources)
	}
	if back.Resources.Limited() != true || (&ContainerResources{CPUSource: ContainerResourceSourceNone, MemorySource: ContainerResourceSourceNone}).Limited() {
		t.Fatal("Limited must answer whether either resource has a limit")
	}
	var none *ContainerResources
	if none.Limited() {
		t.Fatal("no resources means no limit")
	}
}
