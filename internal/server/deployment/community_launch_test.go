package deployment

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
)

// riskyOverrides are the container settings of a deployment that can change
// what runs or reach the node. Each entry is one way to state only that
// setting; both a create and an edit have to find a high risk in it.
var riskyOverrides = map[string]deploy.ContainerOverrides{
	"ModelMountPath":            {ModelMountPath: "/usr/lib/python3/site-packages/vllm"},
	"ExtraMounts.HostPath":      {ExtraMounts: []deploy.ContainerMount{{HostPath: "/srv/a", ContainerPath: "/x"}}},
	"ExtraMounts.Volume":        {ExtraMounts: []deploy.ContainerMount{{Volume: "patches", ContainerPath: "/x"}}},
	"ExtraMounts.ModelID":       {ExtraMounts: []deploy.ContainerMount{{ModelID: 7, ContainerPath: "/opt/engine"}}},
	"ExtraMounts.ContainerPath": {ExtraMounts: []deploy.ContainerMount{{ModelID: 7, ContainerPath: "/usr/local/lib/python3.12/site-packages/vllm"}}},
	"Env":                       {Env: map[string]string{"NVIDIA_GDRCOPY": "enabled"}},
	"DockerArgs":                {DockerArgs: []string{"--use-api-socket"}},
	"EntrypointDisplay":         {EntrypointDisplay: `["python3"]`},
	"CmdDisplay":                {CmdDisplay: `["-c","pass"]`},
	"CommandMode":               {CommandMode: string(deploy.CommandImageEntry)},
}

// plainOverrides neither run anything nor reach the node.
//
// EnvUnset only removes: the environment that is left is judged. A mount's
// size and purpose are descriptions, and ReadOnly is part of the risk of the
// row it belongs to. CommandIncludesPreparation drops the template's
// preparation for a manual script, which is a risk as a whole.
var plainOverrides = strings.Fields("EnvUnset ShmBytes CommandIncludesPreparation ExtraMounts.SizeHint ExtraMounts.ReadOnly ExtraMounts.Purpose")

func highExposures(risks []officialspec.Exposure) []string {
	var out []string
	for _, risk := range risks {
		if risk.Level == "high" {
			out = append(out, risk.Code+" "+risk.Value)
		}
	}
	return out
}

const testImage = "gpuworks/gpuworks-runner:test"

// unplaced is a deployment without a placement (Service.placementVariables).
var unplaced = []map[string]any{nil}

func judged(t *testing.T, launch editedLaunch, snapshot deploy.CatalogSelection) judgedLaunch {
	t.Helper()
	launch.Image = testImage
	out, err := launch.judged(snapshot, nil)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestEveryContainerOverrideIsClassifiedForRisk(t *testing.T) {
	var fields []string
	overrides := reflect.TypeFor[deploy.ContainerOverrides]()
	for i := range overrides.NumField() {
		if field := overrides.Field(i); field.Type == reflect.TypeFor[[]deploy.ContainerMount]() {
			for j := range field.Type.Elem().NumField() {
				fields = append(fields, field.Name+"."+field.Type.Elem().Field(j).Name)
			}
		} else {
			fields = append(fields, field.Name)
		}
	}
	for _, field := range fields {
		if _, risky := riskyOverrides[field]; risky == slices.Contains(plainOverrides, field) {
			t.Errorf("ContainerOverrides field %s: classify it in exactly one of riskyOverrides and plainOverrides", field)
		}
	}
	if len(fields) != len(riskyOverrides)+len(plainOverrides) {
		t.Errorf("a classified field no longer exists: %v", fields)
	}
	launch := judged(t, editedLaunch{}, deploy.CatalogSelection{Engine: "vllm", WeightProvider: "huggingface", WeightRepoID: "someone/x"})
	if plain, err := launch.risks(); err != nil || len(highExposures(plain)) != 0 {
		t.Fatalf("the launch without overrides has high risks: %v %v", plain, err)
	}
	for field, stated := range riskyOverrides {
		launch.input.ContainerOverrides = stated
		created, err := launch.risks()
		if err != nil {
			t.Fatal(field, err)
		}
		edited, err := launch.highRiskParts()
		if err != nil {
			t.Fatal(field, err)
		}
		if len(highExposures(created)) == 0 || len(edited) == 0 {
			t.Errorf("%s: a create shows %q and an edit compares %v, want a high risk in both", field, highExposures(created), edited)
		}
	}
}

// Whatever takes the place of the program or completes it is shown whole, and
// changing any of it is a new risk to an edit.
func TestTheCompleteCommandIsARisk(t *testing.T) {
	wrapper := []string{"/bin/bash", "-c"}
	for name, tc := range map[string]struct {
		entrypoint []string // the template's
		overrides  deploy.ContainerOverrides
		want       string
	}{
		"own entrypoint": {nil, deploy.ContainerOverrides{EntrypointDisplay: `["python3"]`, CmdDisplay: `["/opt/app/serve.py"]`},
			"python3 /opt/app/serve.py"},
		"own entrypoint, engine mode": {nil, deploy.ContainerOverrides{CommandMode: "engine", EntrypointDisplay: `["python3"]`, CmdDisplay: `["-c","a b"]`},
			"python3 -c 'a b'"},
		"template entrypoint": {wrapper, deploy.ContainerOverrides{CmdDisplay: `["exec serve"]`}, "/bin/bash -c 'exec serve'"},
		"template entrypoint replaced": {wrapper, deploy.ContainerOverrides{EntrypointDisplay: "python3", CmdDisplay: "serve.py"},
			"python3 serve.py"},
		"entrypoint in image mode": {wrapper, deploy.ContainerOverrides{CommandMode: "image-entry", CmdDisplay: `["exec serve"]`},
			"/bin/bash -c 'exec serve'"},
		"image's own command":  {nil, deploy.ContainerOverrides{CommandMode: "image-entry"}, "<image entrypoint>"},
		"image mode":           {nil, deploy.ContainerOverrides{CommandMode: "image-entry", CmdDisplay: "serve.py --port 1"}, "<image entrypoint> serve.py --port 1"},
		"manual arguments":     {nil, deploy.ContainerOverrides{CommandMode: "manual", CmdDisplay: `["python3","serve.py"]`}, "python3 serve.py"},
		"manual on entrypoint": {wrapper, deploy.ContainerOverrides{CommandMode: "manual", CmdDisplay: `["exec serve"]`}, "/bin/bash -c 'exec serve'"},
		"manual script":        {wrapper, deploy.ContainerOverrides{CommandMode: "manual", CmdDisplay: "exec serve --port ${PORT}"}, "exec serve --port ${PORT}"},
		"engine arguments":     {nil, deploy.ContainerOverrides{CmdDisplay: "--seed 1"}, "vllm serve --seed 1"},
	} {
		snapshot := deploy.CatalogSelection{Engine: "vllm", Entrypoint: tc.entrypoint, WeightProvider: "huggingface", WeightRepoID: "qwen/x"}
		created, err := judged(t, editedLaunch{Overrides: tc.overrides}, snapshot).risks()
		if err != nil {
			t.Fatal(name, err)
		}
		if got := highExposures(created); !slices.Contains(got, "manual_command "+tc.want) {
			t.Errorf("%s: a create shows %q, want the command %q", name, got, tc.want)
		}
		parts := func(overrides deploy.ContainerOverrides) map[string]string {
			t.Helper()
			out, err := editedLaunch{Image: "gpuworks/gpuworks-runner:test", Overrides: overrides}.highRisks(snapshot, nil, unplaced)
			if err != nil {
				t.Fatal(name, err)
			}
			return out
		}
		before, changed := parts(tc.overrides), tc.overrides
		if strings.HasPrefix(changed.CmdDisplay, "[") {
			changed.CmdDisplay = strings.TrimSuffix(changed.CmdDisplay, "]") + `,"more"]`
		} else {
			changed.CmdDisplay += " more"
		}
		if err := refuseAddedRisks(before, parts(tc.overrides)); err != nil {
			t.Errorf("%s: the same command is refused: %v", name, err)
		}
		if err := refuseAddedRisks(before, parts(changed)); !strings.Contains(refusedFields(err), "spec.manual_command") {
			t.Errorf("%s: another command is accepted by an edit: %v", name, err)
		}
	}
}

// A complete command in engine mode follows what the adapter already put
// behind its program: SGLang's parameters stay, vLLM's are replaced.
func TestTheEngineCommandKeepsItsParameters(t *testing.T) {
	for engine, want := range map[string]bool{"sglang": true, "vllm": false} {
		parts, err := editedLaunch{Quick: deploy.LaunchConfig{TrustRemote: true}, Overrides: deploy.ContainerOverrides{CmdDisplay: "--seed 1"}}.highRisks(
			deploy.CatalogSelection{Engine: engine, WeightProvider: "huggingface", WeightRepoID: "someone/x"}, nil, unplaced)
		if err != nil {
			t.Fatal(engine, err)
		}
		var remote bool
		for part := range parts {
			remote = remote || strings.HasPrefix(part, "trust_remote_code|")
		}
		if remote != want {
			t.Errorf("%s: remote code is a risk %t, want %t: %v", engine, remote, want, parts)
		}
	}
}

// Only a manual script takes over the template's preparation; beside any other
// command it still runs.
func TestThePreparationIsJudgedUnlessAScriptReplacesIt(t *testing.T) {
	for _, tc := range []struct {
		mode, command string
		owns, want    bool
	}{{"", "--seed 1", false, true}, {"manual", `["vllm","serve"]`, true, true}, {"manual", "exec vllm serve", true, false}, {"manual", "exec vllm serve", false, true}} {
		launch := judged(t, editedLaunch{Overrides: deploy.ContainerOverrides{CommandMode: tc.mode, CmdDisplay: tc.command, CommandIncludesPreparation: tc.owns}},
			deploy.CatalogSelection{Engine: "vllm", PreStartArgv: []string{"prepare"}, PreStartScript: "prepare"})
		risks, err := launch.risks()
		if err != nil {
			t.Fatal(err)
		}
		high := highExposures(risks)
		if slices.Contains(high, "pre_start_argv prepare") != tc.want || slices.Contains(high, "pre_start_script prepare") != tc.want {
			t.Errorf("%q %q: risks %q, want the preparation %t", tc.mode, tc.command, high, tc.want)
		}
	}
}
