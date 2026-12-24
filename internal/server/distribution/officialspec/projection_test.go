package officialspec

import (
	"bytes"
	"reflect"
	"testing"
	"testing/fstest"

	"gopkg.in/yaml.v3"

	"gpuworks.ai/gpuworks/internal/server/distribution"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
)

func TestRuntimeFlagRisks(t *testing.T) {
	// These IDs are part of the market's signed manifest, not display labels.
	sp := ic.InferenceSpec{
		Args:       []string{"--device", "npu"},
		DockerArgs: []string{"--security-opt seccomp=unconfined"},
	}
	var high []Exposure
	for _, r := range DeploymentRisks(sp) {
		if r.Level == "high" {
			high = append(high, r)
		}
	}
	want := []Exposure{
		{Risk{"risk-196035b63a95", "privileged_args", "high", "spec.args"}, "--device npu"},
		{Risk{"risk-3d39140a21fe", "privileged_docker_args", "high", "spec.docker_args"}, "--security-opt seccomp=unconfined"},
	}
	if !reflect.DeepEqual(high, want) {
		t.Fatalf("unexpected risk references: %+v", high)
	}
	for _, tc := range []struct {
		flags              string
		privileged, remote bool
	}{
		{"--ipc HOST --trust_remote_code", true, true},
		{"--network=container:other", true, false},
		{"--trust-remote-code", false, true},
		{"--log-driver=binary://driver", true, false},
		{"--log-opt log-path=/tmp/output", true, false},
		{"-itv /models", true, false},
		{"--ipc=private --device-id=0 --username=guest -p8080 --no-trust-remote-code", false, false},
	} {
		p, r := runtimeFlags(tc.flags)
		if p != tc.privileged || r != tc.remote {
			t.Errorf("flags %q: privileged=%t remote=%t", tc.flags, p, r)
		}
	}
}

func TestPDModeProjection(t *testing.T) {
	dir, req, keys, _ := channel(t, false)
	payload, _, err := distribution.Open(dir["nightly.json"].Data, keys)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := distribution.ParseIndex(payload, req.Channel)
	if err != nil {
		t.Fatal(err)
	}
	a, err := ic.ReadPackageArchive(bytes.NewReader(dir[idx.TemplateCatalog.SHA256+".tar.gz"].Data))
	if err != nil {
		t.Fatal(err)
	}
	selection, _, err := a.SelectSpec(req.Model, req.Spec)
	if err != nil {
		t.Fatal(err)
	}
	const canonical = "vllm-nixl-ucx"
	var previous string
	for _, name := range []string{"vllm-nixl", canonical} {
		selection.Models[0].Specs[0].PDMode = name
		flat, err := yaml.Marshal(selection)
		if err != nil {
			t.Fatal(err)
		}
		source, err := yaml.Marshal(selection.Models[0])
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := ic.ParseYAML(flat)
		if err != nil {
			t.Fatal(err)
		}
		tree := fstest.MapFS{"models/" + req.Model + "/model.yaml": {Data: source}}
		signed, err := project(req, parsed, tree)
		if err != nil {
			t.Fatal(err)
		}
		if signed.Files[0].SHA256 != hash(flat) || signed.ConfigSHA == previous {
			t.Fatal("declared PD spelling was lost")
		}
		previous = signed.ConfigSHA
		client, _, _, err := Reconstruct(parsed, fstest.MapFS{"model.yaml": {Data: flat}}, signed)
		if err != nil || !reflect.DeepEqual(client, signed) || parsed.Models[0].Specs[0].PDMode != canonical {
			t.Fatalf("PD mode %q: signed and runtime projections disagree: %v", name, err)
		}
		other := bytes.Replace(flat, []byte("pd_mode: "+name), []byte("pd_mode: vllm-ppu-mooncake"), 1)
		if _, _, _, err := Reconstruct(parsed, fstest.MapFS{"model.yaml": {Data: other}}, signed); err == nil {
			t.Fatal("accepted a different PD mode")
		}
	}
}
