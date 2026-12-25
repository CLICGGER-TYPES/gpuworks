package officialspec

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/engines"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
)

// judgedFields are the parts of a spec that can run code or change what a node
// pulls. Each entry sets nothing but that part and names the field_path the
// rules have to report for it.
var judgedFields = map[string]struct {
	set  func(*ic.InferenceSpec)
	path string
}{
	"Image":                  {func(s *ic.InferenceSpec) { s.Image = "docker.io/someone/engine:v1" }, "spec.image"},
	"ImageSources":           {func(s *ic.InferenceSpec) { s.ImageSources = []string{"docker.io/someone/engine:v1"} }, "spec.image_sources"},
	"Args":                   {func(s *ic.InferenceSpec) { s.Args = []string{"--tool-parser-plugin", "/opt/p.py"} }, "spec.args"},
	"Env":                    {func(s *ic.InferenceSpec) { s.Env = map[string]string{"PYTHONPATH": "/opt/x"} }, "spec.env"},
	"PreStartArgv":           {func(s *ic.InferenceSpec) { s.PreStartArgv = []string{"sh", "-c", "true"} }, "spec.pre_start_argv"},
	"PreStartScript":         {func(s *ic.InferenceSpec) { s.PreStartScript = "true" }, "spec.pre_start_script"},
	"ManualCommand":          {func(s *ic.InferenceSpec) { s.ManualCommand = "exec vllm serve" }, "spec.manual_command"},
	"Entrypoint":             {func(s *ic.InferenceSpec) { s.Entrypoint = []string{"sh"} }, "spec.entrypoint"},
	"DockerArgs":             {func(s *ic.InferenceSpec) { s.DockerArgs = []string{"--privileged"} }, "spec.docker_args"},
	"Assets.File":            {func(s *ic.InferenceSpec) { s.Assets = []ic.Asset{{File: "assets/a.tar.gz"}} }, "spec.assets"},
	"Assets.UnpackTo":        {func(s *ic.InferenceSpec) { s.Assets = []ic.Asset{{UnpackTo: "/opt/x"}} }, "spec.assets"},
	"Weights.Sources.RepoID": {remoteCode(func(s *ic.InferenceSpec) { s.Weights.Sources = []ic.WeightSource{{RepoID: "someone/x"}} }), "spec.args"},
	"Components.Weights.Sources.RepoID": {remoteCode(func(s *ic.InferenceSpec) {
		s.Components = []ic.Component{{Weights: ic.Weights{Sources: []ic.WeightSource{{RepoID: "someone/x"}}}}}
	}), "spec.components"},
	"Components.MountPath": {func(s *ic.InferenceSpec) {
		s.Components = []ic.Component{{MountPath: "/usr/lib/python3/engine", Weights: ic.Weights{Sources: []ic.WeightSource{{RepoID: "someone/x"}}}}}
	}, "spec.components"},
}

func remoteCode(set func(*ic.InferenceSpec)) func(*ic.InferenceSpec) {
	return func(s *ic.InferenceSpec) { set(s); s.Args = []string{"--trust-remote-code"} }
}

// plainFields say what a spec is, how large it is or where it may run. None of
// them reaches a command line as text or names something to pull that a judged
// field does not already cover.
//
// The placement resolver runs in the server's Starlark sandbox, and the text
// it returns is judged as part of the materialized command at deployment. The
// tokenizer reference is pinned to a commit and read as data by benchmarks.
var plainFields = strings.Fields(`
	Name DisplayNameZHCN DisplayNameEN Scenario Engine WeightBytes RuntimeWeightBytes
	GPUs.Vendor GPUs.CC GPUs.Name GPUs.RetiredDisplayTarget GPUs.ArchID
	Assets.SHA256 Assets.SizeBytes
	Weights.Quantization Weights.Sources.Provider Weights.Sources.Revision Weights.Sources.Subfolder
	Components.Name Components.Role Components.ModelID Components.WeightBytes
	Components.Weights.Quantization Components.Weights.Sources.Provider Components.Weights.Sources.Revision Components.Weights.Sources.Subfolder
	PDMode ShmBytes MemlockUnlimited StartTimeoutSec CPULimitMillis MemoryLimitBytes RetiredDisplayProfile
	Dirs.Name Dirs.MountPath Dirs.LimitBytes Dirs.Retain
	Placement.Language Placement.Resolver Placement.MaxNodes Placement.RequireSpecName Placement.DockerBridge
	API.HealthEndpoint API.HealthProbe API.ChatContinuousUsageStats API.TokenizerRef
	API.Operations.RequestDefaults API.Operations.RequestEncoding API.Operations.Type API.Operations.Endpoint API.Operations.Mode
	API.Operations.ExampleInput API.Operations.MaxReferenceImages API.Operations.UserTurnKwargs.List API.Operations.UserTurnKwargs.Fields
	API.Operations.Inputs.Name API.Operations.Inputs.Kind API.Operations.Inputs.Encoding API.Operations.Inputs.Required
	API.Operations.Inputs.Multiple API.Operations.Inputs.MaxItems API.Operations.Inputs.MaxBytes API.Operations.Inputs.Label
	API.Operations.Inputs.Options API.Operations.Inputs.Default API.Operations.Inputs.DefaultsByCount
	API.Operations.Inputs.Formats.MIME API.Operations.Inputs.Formats.Extensions
	API.Routes.Name API.Routes.Path API.Routes.Upstream API.Routes.Methods
	API.Metrics.Endpoint API.Metrics.Port API.Metrics.Format API.Metrics.Inherit API.Metrics.Map.To API.Metrics.Map.Scale
	API.RequestStats.To API.RequestStats.Scale
	PerformanceTradeoffs.Param PerformanceTradeoffs.Reason PerformanceTradeoffs.DetailEN PerformanceTradeoffs.DetailZH PerformanceTradeoffs.Link
	PDPolicy.Fallback PDPolicy.KVLoadFailure MultiNode.Nodes MultiNode.TP MultiNode.PP MultiNode.Replicas
	PDRoles.TP PDRoles.PP PDRoles.Nodes PDRoles.Units
`)

func specFields(t reflect.Type, prefix string) []string {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return []string{prefix}
	}
	var out []string
	for i := range t.NumField() {
		name := t.Field(i).Name
		if prefix != "" {
			name = prefix + "." + name
		}
		out = append(out, specFields(t.Field(i).Type, name)...)
	}
	return out
}

func TestEverySpecFieldIsClassifiedForRisk(t *testing.T) {
	fields := specFields(reflect.TypeFor[ic.InferenceSpec](), "")
	for _, field := range fields {
		_, judged := judgedFields[field]
		if judged == slices.Contains(plainFields, field) {
			t.Errorf("InferenceSpec field %s: classify it in exactly one of judgedFields (it can run code or change what is pulled) and plainFields", field)
		}
	}
	for _, known := range plainFields {
		if !slices.Contains(fields, known) {
			t.Errorf("classified field %s no longer exists", known)
		}
	}
	for name, field := range judgedFields {
		if !slices.Contains(fields, name) {
			t.Errorf("classified field %s no longer exists", name)
		}
		var sp ic.InferenceSpec
		field.set(&sp)
		if !slices.ContainsFunc(DeploymentRisks(sp), func(r Exposure) bool { return r.Level == "high" && r.Field == field.path }) {
			t.Errorf("%s is not reported as a high risk", name)
		}
	}
}

func highRisks(sp ic.InferenceSpec) []string {
	out := []string{}
	for _, r := range DeploymentRisks(sp) {
		if r.Level == "high" {
			out = append(out, r.Code+" "+r.Field+" "+r.Value)
		}
	}
	slices.Sort(out)
	return out
}

func TestLocalRiskRules(t *testing.T) {
	source := func(repos ...string) ic.Weights {
		var w ic.Weights
		for _, repo := range repos {
			w.Sources = append(w.Sources, ic.WeightSource{Provider: "huggingface", RepoID: repo})
		}
		return w
	}
	for name, tc := range map[string]struct {
		sp   ic.InferenceSpec
		want []string
	}{
		"ordinary": {ic.InferenceSpec{Image: "vllm/vllm-openai:v1", Weights: source("someone/x"),
			ImageSources: []string{"quay.io/gpuworks/r:1", "swr.cn-southwest-2.myhuaweicloud.com/gpuworks/r:1", "docker.io/vllm/vllm-openai:v1"},
			Args:         []string{"--tokenizer", "someone/x", "--no-trust-remote-code"}, Env: map[string]string{"OMP_NUM_THREADS": "4", "HF_HUB_OFFLINE": "1"}}, nil},
		"look-alike mirrors": {ic.InferenceSpec{ImageSources: []string{"quay.io/gpuworks2/r:1", "swr.cn-a.example.com/gpuworks/r@sha256:00"}}, []string{
			"third_party_image spec.image_sources swr.cn-a.example.com/gpuworks/r@sha256:00", "third_party_mutable_image spec.image_sources quay.io/gpuworks2/r:1"}},
		"second weight source": {ic.InferenceSpec{Weights: source("qwen/x", "someone/x"), Args: []string{"--trust-remote-code"}}, []string{
			"trust_remote_code spec.args huggingface:qwen/x | huggingface:someone/x · --trust-remote-code"}},
		"first weight source": {ic.InferenceSpec{Weights: source("someone/x", "qwen/x"), Args: []string{"--trust-remote-code"}}, []string{
			"trust_remote_code spec.args huggingface:someone/x | huggingface:qwen/x · --trust-remote-code"}},
		"known weights": {ic.InferenceSpec{Weights: source("qwen/x"), Args: []string{"--trust-remote-code", "--tokenizer=qwen/x"}}, nil},
		"other tokenizer": {ic.InferenceSpec{Weights: source("qwen/x"), Args: []string{"--trust-remote-code", "--tokenizer=someone/x"}}, []string{
			"trust_remote_code spec.args --tokenizer someone/x · --trust-remote-code"}},
		"nested option": {ic.InferenceSpec{Weights: source("qwen/x"), Args: []string{"--speculative-config", `{"model": "someone/d", "trust_remote_code": true}`}}, []string{
			"trust_remote_code spec.args --speculative-config someone/d · --trust-remote-code"}},
		"dotted option": {ic.InferenceSpec{Weights: source("qwen/x"), Args: []string{"--trust-remote-code", "--speculative-config.model", "someone/d", "--hf-overrides.tokenizer=someone/t", "--seed", "someone/m"}}, []string{
			"trust_remote_code spec.args --hf-overrides.tokenizer someone/t · --trust-remote-code", "trust_remote_code spec.args --speculative-config.model someone/d · --trust-remote-code"}},
		"dotted consent": {ic.InferenceSpec{Weights: source("someone/x"), Args: []string{"--speculative-config.trust_remote_code", "true"}}, []string{
			"trust_remote_code spec.args huggingface:someone/x · --trust-remote-code"}},
		"dotted known model": {ic.InferenceSpec{Weights: source("qwen/x"), Args: []string{"--trust-remote-code", "--speculative-config.model", "qwen/d"}}, nil},
		"dotted plugin": {ic.InferenceSpec{Args: []string{"--structured-outputs-config.reasoning_parser_plugin", "/opt/p.py"}}, []string{
			"engine_plugin spec.args --structured-outputs-config.reasoning_parser_plugin /opt/p.py"}},
		"plugin in JSON": {ic.InferenceSpec{Args: []string{"--structured-outputs-config", `{"reasoning_parser_plugin":"/opt/p.py"}`}}, []string{
			`engine_plugin spec.args --structured-outputs-config {"reasoning_parser_plugin":"/opt/p.py"}`}},
		"callable": {ic.InferenceSpec{Engine: engines.Callable, Args: []string{"serve", "x"}}, []string{"custom_entrypoint spec.args serve x"}},
		"environment": {ic.InferenceSpec{Env: map[string]string{"ld_preload": "/x.so", "HF_ENDPOINT": "https://x", "INDEX": "http://x", "HTTPS_PROXY": "x:1"}}, []string{
			"code_loading_env spec.env ld_preload=/x.so", "download_source_env spec.env HF_ENDPOINT=https://x",
			"download_source_env spec.env HTTPS_PROXY=x:1", "download_source_env spec.env INDEX=http://x"}},
	} {
		if got := highRisks(tc.sp); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

// A deployment may run a model of the spec's own sources in the place of the
// primary component, so both lists are judged at its mount path. The other
// components are only ever what they declare.
func TestThePrimaryMountIsJudgedByEveryAcceptedModel(t *testing.T) {
	weights := func(repo string) ic.Weights {
		return ic.Weights{Sources: []ic.WeightSource{{Provider: "huggingface", RepoID: repo}}}
	}
	const engine = "/usr/local/lib/python3.12/site-packages/vllm"
	for _, tc := range []struct{ spec, component, role, path, want string }{
		{"someone/x", "qwen/x", "primary", engine, "huggingface:qwen/x | huggingface:someone/x"},
		{"qwen/x", "someone/x", "primary", engine, "huggingface:someone/x | huggingface:qwen/x"},
		{"someone/x", "someone/x", "primary", engine, "huggingface:someone/x"},
		{"qwen/x", "qwen/x", "primary", engine, ""},
		{"someone/x", "qwen/x", "primary", "/models/main", ""},
		{"someone/x", "qwen/x", "auxiliary", engine, ""},
	} {
		sp := ic.InferenceSpec{Weights: weights(tc.spec), Components: []ic.Component{{Name: "main", Role: tc.role, MountPath: tc.path, Weights: weights(tc.component)}}}
		var want []string
		if tc.want != "" {
			want = []string{"model_mount spec.components " + tc.want + " -> " + tc.path}
		}
		if got := highRisks(sp); !slices.Equal(got, want) {
			t.Errorf("%+v: got %q, want %q", tc, got, want)
		}
	}
}

// The engines take options abbreviated, by short names, dotted and as JSON.
// Each spelling is judged like the full one.
func TestEngineOptionSpellings(t *testing.T) {
	weights := func(repo string) ic.Weights {
		return ic.Weights{Sources: []ic.WeightSource{{Provider: "huggingface", RepoID: repo}}}
	}
	for _, arg := range []string{"--trust-remote", "--trust_remote", "--trust-remote-code", "--trust_remote=true", "--tr", "--config=/model/engine.yaml"} {
		want := []string{"trust_remote_code spec.args huggingface:someone/x · --trust-remote-code"}
		if got := highRisks(ic.InferenceSpec{Weights: weights("someone/x"), Args: []string{arg}}); !slices.Equal(got, want) {
			t.Errorf("%s: got %q, want %q", arg, got, want)
		}
	}
	for _, tc := range []struct {
		args []string
		want string // the option and repository reported, "" for none
	}{
		{[]string{"--tok", "someone/x"}, "--tok someone/x"},
		{[]string{"--speculative-c", `{"model":"someone/x"}`}, "--speculative-c someone/x"},
		{[]string{"--speculative-c.model=someone/x"}, "--speculative-c.model someone/x"},
		{[]string{"-sc", `{"model":"someone/x"}`}, "-sc someone/x"},
		{[]string{`-sc={"model":"someone/x"}`}, "-sc someone/x"},
		{[]string{"-sc.model", "someone/x"}, "-sc.model someone/x"},
		{[]string{"--hf-overrides", `{"auto_map":{"AutoModel":"someone/x--modeling.Net"}}`}, "--hf-overrides someone/x"},
		{[]string{"--hf-overrides.auto_map.AutoModel", "someone/x--modeling.Net"}, "--hf-overrides.auto_map.AutoModel someone/x"},
		{[]string{"--hf-overrides.auto_map.AutoTokenizer+", "qwen/a--t.Slow,someone/x--t.Fast"}, "--hf-overrides.auto_map.AutoTokenizer+ someone/x"},
		{[]string{"--json-model-override-args", `{"auto_map":{"AutoConfig":["someone/x--c.Net"]}}`}, "--json-model-override-args someone/x"},
		{[]string{"--speculative-config", `{"model":"someone\/x"}`}, "--speculative-config someone/x"},
		{[]string{"--speculative-config", `{"alpha":NaN,"model":"someone/x"}`}, "--speculative-config someone/x"},
		{[]string{"--tokenizer", "someone/x:Q4_K_M"}, "--tokenizer someone/x"},
		{[]string{"--speculative-config", `{"model":"someone/x:Q4_K_M"}`}, "--speculative-config someone/x"},
		{[]string{"--speculative-config.model=someone/x:Q4_K_M"}, "--speculative-config.model someone/x"},
		{[]string{"someone/x"}, "--trust-remote-code someone/x"},
		{[]string{"--tokenizer", "qwen/x:Q4_K_M"}, ""},
		{[]string{"-sc", `{"model":"qwen/x"}`}, ""},
		{[]string{"-tp", "2", "--hf-overrides", `{"architectures":["Net"]}`, "--reasoning-parser", "qwen3", "-r", "0", "--kv-transfer-config", `{"kv_connector":"some-plugin"}`}, ""},
	} {
		var want []string
		if tc.want != "" {
			want = []string{"trust_remote_code spec.args " + tc.want + " · --trust-remote-code"}
		}
		sp := ic.InferenceSpec{Weights: weights("qwen/x"), Args: append([]string{"--trust-remote-code"}, tc.args...)}
		if got := highRisks(sp); !slices.Equal(got, want) {
			t.Errorf("%q: got %q, want %q", tc.args, got, want)
		}
	}
	// The model as vLLM's first argument, and remote code the entrypoint allows.
	for _, tc := range []struct{ entrypoint, args []string }{
		{nil, []string{"someone/x", "--trust-remote-code"}},
		{[]string{"vllm", "serve", "--trust-remote-code"}, []string{"someone/x:Q4_K_M"}},
	} {
		got := highRisks(ic.InferenceSpec{Weights: weights("qwen/x"), Entrypoint: tc.entrypoint, Args: tc.args})
		if !slices.Contains(got, "trust_remote_code spec.args someone/x · --trust-remote-code") {
			t.Errorf("%q %q: got %q", tc.entrypoint, tc.args, got)
		}
	}
	// Remote code allowed inside a JSON value, its key written with an escape.
	sp := ic.InferenceSpec{Weights: weights("someone/x"), Args: []string{"--speculative-config", `{"trust\u005fremote_code":true}`}}
	if got := highRisks(sp); len(got) != 1 {
		t.Errorf("escaped key: got %q", got)
	}
	if got := highRisks(ic.InferenceSpec{Args: []string{"--tool-parser", "/opt/p.py"}}); !slices.Equal(got, []string{"engine_plugin spec.args --tool-parser /opt/p.py"}) {
		t.Errorf("abbreviated plugin option: got %q", got)
	}
}

func TestDeclaredRisks(t *testing.T) {
	sp := ic.InferenceSpec{Image: "someone/engine:v1", ManualCommand: "exec engine", PreStartArgv: []string{"true"}}
	refs := func(from []Exposure) []Risk {
		out := []Risk{}
		for _, e := range from {
			out = append(out, e.Risk)
		}
		return out
	}
	local := DeploymentRisks(sp)
	signed, all := refs(signedExposures(sp, "")), refs(local)
	if len(signed) != 2 || len(all) != 4 {
		t.Fatalf("signed %d, local %d", len(signed), len(all))
	}
	partial := slices.DeleteFunc(slices.Clone(all), func(r Risk) bool { return r.Code == "pre_start_argv" })
	for _, declared := range [][]Risk{signed, all, partial} {
		if got := declaredRisks(signed, local, declared); !slices.Equal(got, declared) {
			t.Errorf("refused %v", declared)
		}
	}
	foreign := append(slices.Clone(signed), Risk{ID: "risk-z", Code: "other", Level: "notice", Field: "spec.args"})
	for _, declared := range [][]Risk{{}, signed[:1], foreign} {
		if got := declaredRisks(signed, local, declared); slices.Equal(got, declared) {
			t.Errorf("accepted %v", declared)
		}
	}
}
