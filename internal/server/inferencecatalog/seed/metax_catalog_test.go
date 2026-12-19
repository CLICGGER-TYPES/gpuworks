package seed

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/placement"
)

// The reviewed MetaX release is owned by the package lock: the spec pins the
// digest of the public image, and the entrypoint is the interpreter's
// own vllm. A second literal in this test goes stale when the image changes.
func TestImportableMetaXPackageMatchesImageLock(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..", "build", "inference-templates", "metax-mxc550", "catalog")
	lockBytes, err := os.ReadFile(filepath.Join(root, "..", "image-lock.json"))
	if err != nil {
		t.Fatal(err)
	}
	var lock struct {
		ImageRef       string `json:"image_ref"`
		ManifestDigest string `json:"manifest_digest"`
		Interpreter    string `json:"interpreter"`
	}
	if err := json.Unmarshal(lockBytes, &lock); err != nil {
		t.Fatal(err)
	}
	algorithm, value, _ := strings.Cut(lock.ManifestDigest, ":")
	digestBytes, err := hex.DecodeString(value)
	if err != nil || algorithm != "sha256" || len(digestBytes) != 32 {
		t.Fatalf("invalid locked manifest digest %q", lock.ManifestDigest)
	}
	repository, _, _ := strings.Cut(lock.ImageRef, "@")
	if tag := strings.LastIndex(repository, ":"); tag > strings.LastIndex(repository, "/") {
		repository = repository[:tag]
	}
	if repository == "" || !strings.HasSuffix(lock.Interpreter, "/python") {
		t.Fatalf("incomplete package lock: %+v", lock)
	}
	digest := repository + "@" + lock.ManifestDigest
	entrypoint := []string{strings.TrimSuffix(lock.Interpreter, "python") + "vllm", "serve"}
	var packed bytes.Buffer
	if err := inferencecatalog.PackPackage(&packed, os.DirFS(root)); err != nil {
		t.Fatal(err)
	}
	archive, err := inferencecatalog.ReadPackageArchive(&packed)
	if err != nil {
		t.Fatal(err)
	}
	pkg := archive.Package
	if len(pkg.Catalog.Models) != 1 || len(pkg.Catalog.Models[0].Specs) != 1 {
		t.Fatalf("package shape: %+v", pkg.Manifest)
	}
	model, spec := pkg.Catalog.Models[0], pkg.Catalog.Models[0].Specs[0]
	if model.Source != "user" || spec.Engine != "vllm" {
		t.Fatalf("user spec: %+v", spec)
	}
	if spec.Image != digest {
		t.Fatalf("image = %s, want locked image %s", spec.Image, digest)
	}
	if !reflect.DeepEqual(spec.Entrypoint, entrypoint) {
		t.Fatalf("entrypoint = %v, want direct vllm entrypoint %v", spec.Entrypoint, entrypoint)
	}
	// The agent reports the normalized name, while Add Chip uses the branded
	// hardware-catalog label. Both identify the same card.
	for _, card := range []struct {
		name string
		want bool
	}{
		{"MXC550", true},
		{"MetaX MXC550", true},
		{"MXC550 OAM", false},
		{"MXC500", false},
		{"MXC550-compatible", false},
	} {
		match := chipmatch.Evaluate(chipmatch.GPU{Vendor: accelerator.VendorMetaX, Name: card.name}, chipmatch.Predicate{Vendor: spec.GPUs.Vendor, Name: spec.GPUs.Name})
		if match.Matched != card.want {
			t.Fatalf("match %q = %v, want %v", card.name, match.Matched, card.want)
		}
	}
	// Both weight sources stay pinned to the revisions the deployed snapshot
	// was verified against, file by file.
	wantRevision := map[string]string{
		"huggingface": "c1899de289a04d12100db370d81485cdf75e47ca",
		"modelscope":  "d033240f3f8fbdda767f6c43ba6d856b6871eaa6",
	}
	seen := map[string]bool{}
	for _, source := range spec.Weights.Sources {
		if source.RepoID != "Qwen/Qwen3-0.6B" || wantRevision[source.Provider] != source.Revision {
			t.Fatalf("weight source %+v is not the verified pinned identity", source)
		}
		seen[source.Provider] = true
	}
	if !seen["huggingface"] || !seen["modelscope"] {
		t.Fatalf("weight providers = %v, want both", seen)
	}
	if spec.Weights.Quantization != "bf16" || spec.WeightBytes != 1519209873 {
		t.Fatalf("weights = %+v %d, want the measured BF16 snapshot", spec.Weights, spec.WeightBytes)
	}
	if spec.DisplayNameZHCN != "MXC550 · BF16 · 1 卡" || spec.DisplayNameEN != "MXC550 · BF16 · 1 GPU" {
		t.Fatalf("display names = %q / %q, want MXC550 · BF16 · 1 卡 / MXC550 · BF16 · 1 GPU", spec.DisplayNameZHCN, spec.DisplayNameEN)
	}
	// Which cards a container gets is the grant's: the spec states no card
	// selection key, so nothing it carries is warned about or overridden.
	for _, key := range []string{"MACA_VISIBLE_DEVICES", "CUDA_VISIBLE_DEVICES"} {
		if _, stated := spec.Env[key]; stated {
			t.Fatalf("spec states %s, which the agent's grant owns", key)
		}
	}
	if spec.Env["USE_FLAGGEMS"] != "0" {
		t.Fatalf("env = %v, want USE_FLAGGEMS=0 from the public-image run", spec.Env)
	}
	if spec.API == nil || spec.API.HealthEndpoint != "/health" {
		t.Fatalf("api = %+v, want a declared health endpoint", spec.API)
	}
	chat := false
	for _, operation := range spec.API.Operations {
		if operation.Type == "openai.chat" && operation.Endpoint == "/v1/chat/completions" {
			chat = true
		}
	}
	if !chat {
		t.Fatalf("operations = %+v, want openai.chat", spec.API.Operations)
	}
	// One whole 64 GiB card on one node, and nothing the container device
	// view was not verified for.
	resolved, err := placement.Resolve(context.Background(), spec.Placement.Resolver, placement.GPU{Count: 1, NNodes: 1, MinMemoryGiB: 64, Vendor: accelerator.VendorMetaX})
	if err != nil || resolved.Reason != "" {
		t.Fatalf("resolver = %+v, err = %v", resolved, err)
	}
	for _, tc := range []struct {
		count  int
		nodes  int
		memory float64
	}{{0, 1, 64}, {2, 1, 64}, {4, 1, 64}, {8, 1, 64}, {1, 2, 64}, {1, 1, 32}} {
		rejected, err := placement.Resolve(context.Background(), spec.Placement.Resolver, placement.GPU{Count: tc.count, NNodes: tc.nodes, MinMemoryGiB: tc.memory, Vendor: accelerator.VendorMetaX})
		if err != nil || rejected.Reason == "" {
			t.Fatalf("accepted %d card(s) on %d node(s) of %g GiB: %+v %v", tc.count, tc.nodes, tc.memory, rejected, err)
		}
	}
}

// The launch the platform assembles from the package: the image's own vllm
// serves the mounted model on one card, with no distributed degree, the
// verified eager mode and no card selection key of its own.
func TestMetaXPackageLaunchArguments(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..", "build", "inference-templates", "metax-mxc550", "catalog")
	var packed bytes.Buffer
	if err := inferencecatalog.PackPackage(&packed, os.DirFS(root)); err != nil {
		t.Fatal(err)
	}
	archive, err := inferencecatalog.ReadPackageArchive(&packed)
	if err != nil {
		t.Fatal(err)
	}
	spec := archive.Package.Catalog.Models[0].Specs[0]
	engine, err := deploy.SelectEngine(spec.Engine)
	if err != nil {
		t.Fatal(err)
	}
	materialized, err := deploy.Materialize(deploy.MaterializeInput{
		Engine: spec.Engine, EngineVersion: "0.32.0", Raw: map[string]any{}, TemplateArgs: spec.Args,
	})
	if err != nil {
		t.Fatal(err)
	}
	launch, err := deploy.ResolveLaunch(deploy.ResolveLaunchInput{
		Engine: engine, Image: spec.Image, Entrypoint: spec.Entrypoint, APIContract: spec.API,
		Params: deploy.Params{
			Vendor: accelerator.VendorMetaX, RuntimeDriver: "docker", ModelPath: "/model", APIPort: 30000,
			AssignedGPUs: 1, TensorParallel: 1, NNodes: 1,
			Quick: materialized.Quick, TemplateArgs: materialized.TemplateResidual,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(launch.Argv) == 0 || launch.Argv[0] != "/model" {
		t.Fatalf("argv = %v, want the mounted model first", launch.Argv)
	}
	if degree, ok := deploy.LaunchFlag(launch.Argv, "--tensor-parallel-size"); !ok || degree != "1" {
		t.Fatalf("tensor-parallel-size = %q (%v), want 1", degree, ok)
	}
	for _, flag := range []string{"--nnodes", "--node-rank", "--pipeline-parallel-size"} {
		if _, present := deploy.LaunchFlag(launch.Argv, flag); present {
			t.Fatalf("argv states %s, which this single-card profile does not use: %v", flag, launch.Argv)
		}
	}
	for _, flag := range []string{"--trust-remote-code", "--enforce-eager"} {
		if !slices.Contains(launch.Argv, flag) {
			t.Fatalf("argv = %v, want %s from the verified public-image run", launch.Argv, flag)
		}
	}
	if strings.Contains(strings.Join(launch.Argv, " "), "/opt/conda/bin/vllm") {
		t.Fatalf("argv repeats the entrypoint: %v", launch.Argv)
	}
}
