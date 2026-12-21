package seed

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/placement"
)

// hygonSGLangPageSize is the KV page size for the Hygon DTK flash-attention
// backend. Its kernel (flash_attn_interface.vllm_mha_varlen_fwd)
// only accepts 64-token paged KV blocks, and SGLang's default page size of 1
// passes weight loading, graph capture and the health check, then dies on the
// first forward_extend with "Paged KV cache block size must be 64" and a
// VMFault. The backend is picked automatically on DCU when
// --attention-backend is absent, so the requirement is the engine build's, not
// something a spec opts into by naming fa3. DeepSeek V4 uses its own backend.
const hygonSGLangPageSize = "64"

// isHygonSGLangSpec reports whether the spec runs SGLang on DTK. The vendor
// predicate is what the scheduler matches on; the image check also catches a
// spec whose vendor was mistyped, which would otherwise slip out of this guard
// while still launching the DTK build.
func isHygonSGLangSpec(spec inferencecatalog.InferenceSpec) bool {
	if spec.Engine != "sglang" {
		return false
	}
	return spec.GPUs.Vendor == accelerator.VendorHygon || strings.Contains(strings.ToLower(spec.Image), "dtk")
}

// hygonSGLangPageSizeProblem names what is wrong with a spec's page size, or
// returns "" when the spec pins the page size the DTK build requires.
func hygonSGLangPageSizeProblem(args []string) string {
	want := hygonSGLangPageSize
	if commandFlagValue(args, "--attention-backend") == "dsv4" {
		want = "256"
	}
	if count := commandFlagCount(args, "--page-size"); count != 1 {
		return "has " + strconv.Itoa(count) + " --page-size flags, want exactly one --page-size " + want
	}
	if got := commandFlagValue(args, "--page-size"); got != want {
		return "pins --page-size " + got + ", the selected Hygon attention backend requires " + want
	}
	return ""
}

// TestEveryHygonSGLangSpecPinsTheDTKPageSize sweeps the built-in catalog by
// spec (backend and engine), not by file, because one model.yaml mixes
// vendors. The count guard keeps the sweep from going green because the
// predicate stopped matching anything.
func TestEveryHygonSGLangSpecPinsTheDTKPageSize(t *testing.T) {
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	judged := 0
	for _, model := range catalog.Models {
		for _, spec := range model.Specs {
			if !isHygonSGLangSpec(spec) {
				continue
			}
			judged++
			if problem := hygonSGLangPageSizeProblem(spec.Args); problem != "" {
				t.Errorf("%s/%s %s: %v", model.ModelID, spec.Name, problem, spec.Args)
			}
		}
	}
	if judged < 1 {
		t.Fatal("no Hygon SGLang spec found; the predicate no longer matches the catalog")
	}
	t.Logf("checked %d Hygon SGLang specs", judged)
}

func TestDeepSeekV4FlashK100TP8(t *testing.T) {
	_, spec := catalogSpec(t, "deepseek-ai/deepseek-v4-flash", "int8-sglang-hygon-k100-tp8")
	engine, err := deploy.SelectEngine(spec.Engine)
	if err != nil {
		t.Fatal(err)
	}
	for flag, want := range map[string]string{"--attention-backend": "dsv4", "--page-size": "256", "--tp-size": "8"} {
		if got := commandFlagValue(spec.Args, flag); got != want {
			t.Errorf("%s = %q, want %q", flag, got, want)
		}
	}
	for _, key := range []string{"SGLANG_OPT_SWIGLU_CLAMP_FUSION", "SGLANG_OPT_USE_JIT_KERNEL_FUSED_TOPK"} {
		if spec.Env[key] != "0" {
			t.Errorf("%s must be disabled on HIP", key)
		}
	}
	for _, tc := range []struct {
		nodes, cardsPerNode int
		accept              bool
	}{{2, 4, true}, {1, 8, true}, {1, 4, false}, {2, 8, false}, {4, 2, false}} {
		result, err := placement.Resolve(t.Context(), spec.Placement.Resolver, placement.GPU{Count: tc.cardsPerNode, NNodes: tc.nodes})
		if err != nil {
			t.Fatal(err)
		}
		accepted := result.Reason == ""
		if accepted {
			_, err = deploy.ResolveLaunch(deploy.ResolveLaunchInput{
				Engine: engine,
				Params: deploy.Params{
					ModelPath: "/model", APIPort: 30000, TensorParallel: tc.nodes * tc.cardsPerNode,
					AssignedGPUs: tc.cardsPerNode, NNodes: tc.nodes,
					TemplateArgs: spec.Args, TemplateEnv: spec.Env,
				},
				APIContract: spec.API,
			})
			accepted = err == nil
		}
		if accepted != tc.accept {
			t.Errorf("%d nodes x %d cards: want accept=%t, placement=%q, launch=%v", tc.nodes, tc.cardsPerNode, tc.accept, result.Reason, err)
		}
	}
}

// TestHygonSGLangPageSizeGuardRejectsAViolation proves the sweep above is not
// green because the guard is inert: dropping the flag, or pinning another
// value, is reported.
func TestHygonSGLangPageSizeGuardRejectsAViolation(t *testing.T) {
	_, spec := catalogSpec(t, "qwen/qwen3-4b", "bf16-sglang-hygon-7a8f6f7b")
	if !isHygonSGLangSpec(spec) {
		t.Fatal("the reference Hygon SGLang spec is not recognised as one")
	}
	if problem := hygonSGLangPageSizeProblem(spec.Args); problem != "" {
		t.Fatalf("reference spec is expected to pass: %s", problem)
	}
	for name, args := range map[string][]string{
		"flag dropped":     dropArgumentPair(spec.Args, "--page-size", hygonSGLangPageSize),
		"another value":    replaceArgumentValue(spec.Args, "--page-size", "1"),
		"flag given twice": append(append([]string(nil), spec.Args...), "--page-size", hygonSGLangPageSize),
	} {
		if hygonSGLangPageSizeProblem(args) == "" {
			t.Errorf("%s: guard accepted %v", name, args)
		}
	}
}

// TestHygonSGLangSpecLaunchesWithThePageSizeOnce runs the real catalog spec
// through the argv assembly the deployment uses, so the assertion is on the
// command line the container gets rather than on the YAML.
func TestHygonSGLangSpecLaunchesWithThePageSizeOnce(t *testing.T) {
	_, spec := catalogSpec(t, "qwen/qwen3-4b", "bf16-sglang-hygon-7a8f6f7b")
	engine, err := deploy.SelectEngine(spec.Engine)
	if err != nil {
		t.Fatal(err)
	}
	launch := func(extra []string) []string {
		t.Helper()
		resolved, err := deploy.ResolveLaunch(deploy.ResolveLaunchInput{
			Engine: engine,
			Params: deploy.Params{
				ModelPath: "/model", APIPort: 30000, TensorParallel: 1,
				TemplateArgs: spec.Args, TemplateEnv: spec.Env, ExtraArgs: extra,
			},
			PlacementVariables: map[string]any{"GPU_COUNT": int64(1), "TP_SIZE": int64(1), "SP_DEGREE": int64(1)},
			APIContract:        spec.API,
		})
		if err != nil {
			t.Fatal(err)
		}
		return append(append([]string(nil), resolved.Entrypoint...), resolved.Argv...)
	}

	command := launch(nil)
	if got, count := commandFlagValue(command, "--page-size"), commandFlagCount(command, "--page-size"); got != hygonSGLangPageSize || count != 1 {
		t.Fatalf("launched --page-size %q (%d flags), want %s once: %v", got, count, hygonSGLangPageSize, command)
	}
	if got := commandFlagValue(command, "--attention-backend"); got != "fa3" {
		t.Errorf("launched --attention-backend %q, want fa3: %v", got, command)
	}

	// A page size the user sets explicitly keeps priority over the template's,
	// and the engine still sees the flag once: it keeps whichever copy it
	// parses last, so a duplicate would silently pick a side.
	overridden := launch([]string{"--page-size", "128"})
	if got, count := commandFlagValue(overridden, "--page-size"), commandFlagCount(overridden, "--page-size"); got != "128" || count != 1 {
		t.Fatalf("user --page-size 128 launched as %q (%d flags): %v", got, count, overridden)
	}
}

func TestDeepSeekV41K100UsesSGLangLaunch(t *testing.T) {
	model, spec := catalogSpec(t, "deepseek-ai/deepseek-v4.1-flash-1214", "w4a8-sglang-hygon-k100ai-tp8-dspark")
	gpu := placement.GPU{Vendor: "hygon", Count: 8, NNodes: 1, MinMemoryGiB: 64}
	result, err := placement.Resolve(t.Context(), spec.Placement.Resolver, gpu)
	if err != nil || result.Reason != "" || result.Variables["TP_SIZE"] != int64(8) {
		t.Fatalf("K100 AI TP8 placement: %+v, %v", result, err)
	}
	engine, err := deploy.SelectEngine(spec.Engine)
	if err != nil {
		t.Fatal(err)
	}
	launch, warnings, err := deploy.ResolveLaunchWithWarnings(deploy.ResolveLaunchInput{
		Engine: engine, Entrypoint: spec.Entrypoint, APIContract: spec.API, PlacementVariables: result.Variables,
		PreStartScript: spec.PreStartScript, TemplateShmBytes: spec.ShmBytes, TemplateMemlockUnlimited: spec.MemlockUnlimited,
		Params: deploy.Params{Vendor: gpu.Vendor, AssignedGPUs: gpu.Count, TensorParallel: gpu.Count,
			ModelPath: "/model", APIPort: 30000, TemplateArgs: spec.Args, TemplateEnv: spec.Env},
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd := append(slices.Clone(launch.Entrypoint), launch.Argv...)
	if len(cmd) < 3 || !slices.Equal(cmd[:3], []string{"python", "-m", "sglang.launch_server"}) {
		t.Error("expected direct SGLang launch for dialect detection")
	}
	for _, w := range warnings {
		if w.Code == messages.WarningEngramManualUnchecked {
			t.Error("the platform must be able to check the Engram launch")
		}
	}
	if launch.ShmBytes != 256<<30 || commandFlagValue(launch.DockerArgs, "--ulimit") != "memlock=-1:-1" {
		t.Errorf("shared Engram needs 256 GiB shm and unlimited memlock, got %d and %v", launch.ShmBytes, launch.DockerArgs)
	}
	if !slices.Contains(model.InputModalities, "image") || slices.Contains(cmd, "--language-only") {
		t.Error("K100 AI must accept image input")
	}
	for flag, want := range map[string]string{
		"--tp-size": "8", "--context-length": "1048576", "--max-total-tokens": "1114112",
		"--max-running-requests": "8", "--max-queued-requests": "16",
		"--chunked-prefill-size": "8192", "--max-prefill-tokens": "8192",
		"--speculative-algorithm": "DSPARK", "--speculative-dspark-block-size": "4",
		"--prefill-decode-interval": "160", "--cuda-graph-max-bs-decode": "8",
		"--mem-fraction-static": "0.87",
	} {
		if got := commandFlagValue(cmd, flag); got != want || commandFlagCount(cmd, flag) != 1 {
			t.Errorf("expected one %s %s in K100 AI command, got %q in %v", flag, want, got, cmd)
		}
	}
	const graphFlag = "--cuda-graph-bs-decode"
	graphIndex := slices.Index(cmd, graphFlag)
	if graphIndex < 0 || commandFlagCount(cmd, graphFlag) != 1 {
		t.Fatalf("expected one %s list in %v", graphFlag, cmd)
	}
	sizes := cmd[graphIndex+1:]
	if next := slices.IndexFunc(sizes, func(s string) bool { return strings.HasPrefix(s, "--") }); next >= 0 {
		sizes = sizes[:next]
	}
	if !slices.Equal(sizes, []string{"1", "2", "3", "4", "5", "6", "7", "8"}) {
		t.Errorf("expected decode graphs for batch sizes 1 through 8, got %v", sizes)
	}
	if got := launch.Env["PYTORCH_ALLOC_CONF"]; got != "per_process_memory_fraction:0.98,garbage_collection_threshold:0.85" {
		t.Errorf("unexpected allocator settings for 1M context: %q", got)
	}
	if slices.Contains(cmd, "--disable-radix-cache") {
		t.Error("production deployments must allow prefix reuse")
	}
	if spec.Env["SGLANG_HCU_DSV41_ENGRAM_HOST_TABLE_LAYOUT"] != "shared" ||
		len(spec.Assets) != 1 || !strings.Contains(launch.PreStartScript, spec.Assets[0].UnpackTo+"/prepare_engram.py") {
		t.Error("shared Engram needs the K100 allocator setup on NUMA-restricted containers")
	}
}
