package planning

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// kvImageFixture is a store with one catalog image declaring KV offload
// facts (ADR 0098), one model and one node reporting kernel.
func kvImageFixture(t *testing.T, name string, image store.Image, kernel string) (*store.Store, *store.Model, *store.Node) {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, "planning_kv_image_"+name), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	image.Source, image.Enabled, image.Engine = "official", true, "vllm"
	if _, err := st.UpsertImage(&image); err != nil {
		t.Fatal(err)
	}
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/fixture-0.6b", Name: "fixture", WeightBytes: 1 << 30, Arch: "qwen3"})
	if err != nil {
		t.Fatal(err)
	}
	node, err := st.RegisterNode(name+"-node", store.HashToken("token"), name+"-node")
	if err != nil {
		t.Fatal(err)
	}
	node.Kernel = kernel
	node.GPUs = []store.GPU{{Index: 0, MemoryTotal: 80 << 30, Vendor: "nvidia", ArchID: "sm_80", ComputeCapability: "8.0"}}
	return st, model, node
}

func kvImageRequest(model *store.Model, node *store.Node, image string, quick deploy.LaunchConfig) LaunchRequest {
	selection, _ := deploy.DecodeCatalogSelection([]byte(`{"engine":"vllm","spec_name":"plain","spec_source":"upstream"}`))
	quick.MaxModelLen = 2048
	return LaunchRequest{
		Engine: "vllm", Model: model, Node: node, Selection: selection, Preview: true,
		Placement: Placement{GPUIndexes: []int{0}}, Topology: DistTopology{NNodes: 1, Role: "leader"},
		ModelMount: deploy.DefaultModelMount, ServedName: "fixture", Quick: quick,
		Source: LaunchSourceFromRequest(image, deploy.ContainerOverrides{}, deploy.ResourceLayer{}),
	}
}

var diskTier = deploy.LaunchConfig{KVOffloadingSize: 2, KVDiskOffload: true, SharedKVDir: "/kv-cache"}

// The launch reads its image's declaration from the catalog: the tier the
// image cannot run is refused, and the HMA flag it needs is in the preview.
func TestPlanLaunchHoldsTheLaunchToItsImagesKVDeclaration(t *testing.T) {
	const ref = "registry.example/vllm:needs-hma-off"
	st, model, node := kvImageFixture(t, "declaration", store.Image{ImageRef: ref, KVMemoryTier: "supported", KVDiskTier: "unsupported", KVNeedsHMAOff: true}, "6.8.0-147-generic")

	plan, err := PlanLaunch(context.Background(), st, storeNetworks(st), kvImageRequest(model, node, ref, deploy.LaunchConfig{KVOffloadingSize: 2}))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(plan.Resolved.Argv, "--disable-hybrid-kv-cache-manager") {
		t.Fatalf("preview argv = %v, want the flag the image needs", plan.Resolved.Argv)
	}

	_, err = PlanLaunch(context.Background(), st, storeNetworks(st), kvImageRequest(model, node, ref, diskTier))
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Code() != messages.ErrorKVOffloadTierUnsupportedByImage || product.Params()["tier"] != "disk" {
		t.Fatalf("error = %v, want %s for the disk tier", err, messages.ErrorKVOffloadTierUnsupportedByImage)
	}
}

// A template that pins the image through its private registry digest still
// reaches the declaration the official catalog row records for that content
// (GWKS-1086). Only official rows are asked, and only a well-formed digest
// pin takes the shortcut.
func TestPlanLaunchReadsADigestPinnedImagesKVDeclaration(t *testing.T) {
	const (
		ref    = "gpuworks/gpuworks-runner:xre5.0.21.46-vllm0.25.1-r1"
		digest = "sha256:33d94768ff9a895bdc8874cae09940aede1b0e88218e52ed52231b8f86a91beb"
		pin    = "registry.zstack.ai/gpuworks/gpuworks-runner@" + digest
	)
	st, model, node := kvImageFixture(t, "digest-pin", store.Image{ImageRef: ref, RegistryDigest: digest, KVMemoryTier: "unsupported"}, "6.8.0-147-generic")
	official, err := st.ResolveImageRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	lookup := lookupCatalogImage(st, pin)
	declaration := lookup.declarationRow()
	if lookup.row() != nil || declaration == nil || declaration.ID != official.ID || declaration.RegistryDigest != official.RegistryDigest {
		t.Fatalf("unresolved pin lookup = row %+v, declaration %+v; want no ordinary row and the official declaration %+v", lookup.row(), declaration, official)
	}

	_, err = PlanLaunch(context.Background(), st, storeNetworks(st), kvImageRequest(model, node, pin, deploy.LaunchConfig{KVOffloadingSize: 2}))
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Code() != messages.ErrorKVOffloadTierUnsupportedByImage || product.Params()["image"] != pin || product.Params()["tier"] != "memory" {
		t.Fatalf("error = %v, want %s for the pin", err, messages.ErrorKVOffloadTierUnsupportedByImage)
	}

	// Uppercase hex digest pins normalize to match the stored lowercase digest.
	upperPin := "registry.zstack.ai/gpuworks/gpuworks-runner@SHA256:" + strings.ToUpper(digest[len("sha256:"):])
	if _, err := PlanLaunch(context.Background(), st, storeNetworks(st), kvImageRequest(model, node, upperPin, deploy.LaunchConfig{KVOffloadingSize: 2})); !errors.As(err, &product) || product.Code() != messages.ErrorKVOffloadTierUnsupportedByImage {
		t.Fatalf("uppercase digest error = %v, want %s", err, messages.ErrorKVOffloadTierUnsupportedByImage)
	}

	// An unknown digest names no declaration, and a malformed pin is not read
	// as one: both launches keep the native tier they ask for.
	for _, unknown := range []string{
		"registry.zstack.ai/gpuworks/gpuworks-runner@sha256:" + "0" + digest[len("sha256:0"):],
		"registry.zstack.ai/gpuworks/gpuworks-runner@not-a-digest",
		"@" + digest,
	} {
		plan, err := PlanLaunch(context.Background(), st, storeNetworks(st), kvImageRequest(model, node, unknown, deploy.LaunchConfig{KVOffloadingSize: 2}))
		if err != nil || !plan.Output.Result.OK {
			t.Fatalf("%s: result = %+v err=%v", unknown, plan.Output.Result, err)
		}
	}
}

// A custom alias can carry the official image's content digest in its
// registry_sources even though its own row, being non-official, declares no
// tier. General resolution reaches that custom row first; the declaration
// still comes from the official digest (GWKS-1086).
func TestPlanLaunchPrefersTheOfficialDigestDeclarationOverACustomAlias(t *testing.T) {
	const (
		ref    = "gpuworks/gpuworks-runner:xre5.0.21.46-vllm0.25.1-r1"
		digest = "sha256:33d94768ff9a895bdc8874cae09940aede1b0e88218e52ed52231b8f86a91beb"
		pin    = "mirror.example/team/xre@" + digest
	)
	st, model, node := kvImageFixture(t, "alias-pin", store.Image{ImageRef: ref, RegistryDigest: digest, KVMemoryTier: "unsupported", KVDiskTier: "unsupported"}, "6.8.0-147-generic")
	if _, err := st.UpsertImage(&store.Image{
		ImageRef: "mirror.example/team/xre:r1", Source: "custom", Engine: "vllm", Enabled: true, AutoSelect: "manual",
		RegistrySources: fmt.Sprintf(`[%q]`, pin),
	}); err != nil {
		t.Fatal(err)
	}
	if alias, err := st.ResolveImageRef(pin); err != nil || alias.Source != "custom" {
		t.Fatalf("alias resolution = %+v, %v; the regression needs the custom row first", alias, err)
	}

	for _, tc := range []struct {
		name  string
		quick deploy.LaunchConfig
		tier  string
		key   string
	}{
		{"memory", deploy.LaunchConfig{KVOffloadingSize: 2}, "memory", "kv_offloading_size"},
		{"disk", deploy.LaunchConfig{KVDiskOffload: true, SharedKVDir: "/kv-cache"}, "disk", "kv_disk_offload"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := PlanLaunch(context.Background(), st, storeNetworks(st), kvImageRequest(model, node, pin, tc.quick))
			var product *messages.ProductError
			if !errors.As(err, &product) || product.Code() != messages.ErrorKVOffloadTierUnsupportedByImage ||
				product.Params()["image"] != pin || product.Params()["tier"] != tc.tier || product.Params()["key"] != tc.key {
				t.Fatalf("error = %v, want %s for %s with the pin", err, messages.ErrorKVOffloadTierUnsupportedByImage, tc.tier)
			}
		})
	}
}

// The official declaration row must not replace the alias's node-cache or size
// identity. With offload disabled, a present custom alias and an absent official
// row stay cached for the plan, agree with delivery, and fit a disk too small
// for the official estimate; reversing the presence states reverses the refusal.
func TestPlanLaunchKeepsTheAliasNodeCacheIdentityForAnOfficialDigestDeclaration(t *testing.T) {
	const (
		ref    = "gpuworks/gpuworks-runner:xre5.0.21.46-vllm0.25.1-r1"
		digest = "sha256:33d94768ff9a895bdc8874cae09940aede1b0e88218e52ed52231b8f86a91beb"
		pin    = "mirror.example/team/xre@" + digest
	)
	st, model, node := kvImageFixture(t, "alias-cache", store.Image{
		ImageRef: ref, RegistryDigest: digest, KVMemoryTier: "unsupported", KVDiskTier: "unsupported",
		SizeBytes: 12 << 30,
	}, "6.8.0-147-generic")
	alias, err := st.UpsertImage(&store.Image{
		ImageRef: "mirror.example/team/xre:r1", Source: "custom", Engine: "vllm", Enabled: true, AutoSelect: "manual",
		RegistrySources: fmt.Sprintf(`[%q]`, pin), SizeBytes: 8 << 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	official, err := st.ResolveImageRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	if resolved, err := st.ResolveImageRef(pin); err != nil || resolved.ID != alias.ID {
		t.Fatalf("alias resolution = %+v, %v; the regression needs the custom row first", resolved, err)
	}
	if _, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: node.ID, State: proto.MFPresent, Path: "/models/fixture"}); err != nil {
		t.Fatal(err)
	}
	node.RuntimeDriver = "docker"
	node.PathUsage = `[{"kind":"models","path":"/models","available_bytes":5000000000,"total_bytes":10000000000},{"kind":"docker","path":"/var/lib/docker","available_bytes":4294967296,"total_bytes":10000000000}]`
	request := kvImageRequest(model, node, pin, deploy.LaunchConfig{})
	request.Preview = false
	request.APIPort = 31000
	request.Source = LaunchSourceFromDeployment(&store.Deployment{Image: pin})

	setPresent := func(imageID uint, present bool) {
		t.Helper()
		state := store.ImageStateAbsent
		if present {
			state = store.ImageStatePresent
		}
		if _, err := st.UpsertImageNode(&store.ImageNode{ImageID: imageID, ImageVersionID: imageID, NodeID: node.ID, State: state}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name            string
		aliasPresent    bool
		officialPresent bool
		wantOK          bool
	}{
		{"alias-present-official-absent", true, false, true},
		{"alias-absent-official-present", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setPresent(alias.ID, tc.aliasPresent)
			setPresent(official.ID, tc.officialPresent)
			plan, err := PlanLaunch(context.Background(), st, storeNetworks(st), request)
			if err != nil {
				t.Fatal(err)
			}
			if plan.Input.RuntimeImageCached == nil || *plan.Input.RuntimeImageCached != tc.aliasPresent {
				t.Fatalf("RuntimeImageCached = %v, want %t from the alias row", plan.Input.RuntimeImageCached, tc.aliasPresent)
			}
			if plan.Input.RuntimeImageBytes != alias.SizeBytes {
				t.Fatalf("RuntimeImageBytes = %d, want alias size %d", plan.Input.RuntimeImageBytes, alias.SizeBytes)
			}
			if plan.Output.Result.OK != tc.wantOK {
				t.Fatalf("plan result = %+v, want OK=%t", plan.Output.Result, tc.wantOK)
			}
			if !tc.wantOK && plan.Output.Result.Message.Code != scheduler.ReasonInsufficientRuntimeDisk {
				t.Fatalf("refusal = %+v, want %s", plan.Output.Result.Message, scheduler.ReasonInsufficientRuntimeDisk)
			}
		})
	}

	// A caller-supplied observation overrides the node-cache row in either case.
	observed := true
	setPresent(alias.ID, false)
	setPresent(official.ID, false)
	request.RuntimeImageCached = &observed
	plan, err := PlanLaunch(context.Background(), st, storeNetworks(st), request)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Output.Result.OK || plan.Input.RuntimeImageCached != request.RuntimeImageCached {
		t.Fatalf("caller-supplied cache observation was not preserved: cached=%v result=%+v", plan.Input.RuntimeImageCached, plan.Output.Result)
	}
}

// A node whose kernel is below the image's disk tier floor is refused for a
// launch with the disk tier, and only for that launch.
func TestPlanLaunchRefusesANodeBelowTheImagesDiskTierKernel(t *testing.T) {
	const ref = "registry.example/vllm:disk-floor"
	st, model, node := kvImageFixture(t, "kernel", store.Image{ImageRef: ref, KVDiskMinKernel: "5.14"}, "4.19.90-89.20.v2401.ky10.x86_64")

	plan, err := PlanLaunch(context.Background(), st, storeNetworks(st), kvImageRequest(model, node, ref, diskTier))
	if err != nil {
		t.Fatal(err)
	}
	if plan.Output.Result.OK || plan.Output.Result.Message.Code != scheduler.ReasonKVDiskKernelTooOld {
		t.Fatalf("result = %+v", plan.Output.Result)
	}
	if params := plan.Output.Result.Message.Params; params["kernel"] != node.Kernel || params["min_kernel"] != "5.14" {
		t.Fatalf("params = %v", params)
	}

	plan, err = PlanLaunch(context.Background(), st, storeNetworks(st), kvImageRequest(model, node, ref, deploy.LaunchConfig{KVOffloadingSize: 2}))
	if err != nil || !plan.Output.Result.OK {
		t.Fatalf("the memory tier alone: result = %+v err=%v", plan.Output.Result, err)
	}

	node.Kernel = "5.15.0-113-generic"
	plan, err = PlanLaunch(context.Background(), st, storeNetworks(st), kvImageRequest(model, node, ref, diskTier))
	if err != nil || !plan.Output.Result.OK {
		t.Fatalf("a node at the floor: result = %+v err=%v", plan.Output.Result, err)
	}
}

// The disk tier stated as a raw --kv-transfer-config, with no quick
// parameter, is the disk tier all the same: the floor reads the final command.
func TestPlanLaunchHoldsARawDiskTierToTheKernelFloor(t *testing.T) {
	const ref = "registry.example/vllm:raw-disk-floor"
	st, model, node := kvImageFixture(t, "raw-disk", store.Image{ImageRef: ref, KVDiskMinKernel: "5.14"}, "4.19.90-89.20.v2401.ky10.x86_64")
	req := kvImageRequest(model, node, ref, deploy.LaunchConfig{})
	req.ExtraArgs = []string{"--kv-transfer-config", `{"kv_connector":"OffloadingConnector","kv_role":"kv_both","kv_connector_extra_config":{"spec_name":"TieringOffloadingSpec","cpu_bytes_to_use":1073741824,"secondary_tiers":[{"type":"fs","root_dir":"/kv","n_read_threads":4,"n_write_threads":4}]}}`}
	plan, err := PlanLaunch(context.Background(), st, storeNetworks(st), req)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Output.Result.OK || plan.Output.Result.Message.Code != scheduler.ReasonKVDiskKernelTooOld {
		t.Fatalf("result = %+v", plan.Output.Result)
	}
}

func TestMooncakeImageAdmissionOnStoredLaunch(t *testing.T) {
	const ref = "registry.example/vllm:without-mooncake"
	st, model, node := kvImageFixture(t, "mooncake", store.Image{ImageRef: ref, MooncakeSupported: new(false)}, "6.8.0")
	req := kvImageRequest(model, node, ref, deploy.LaunchConfig{})
	req.Preview = false
	req.APIPort = 31000
	req.PD = &deploy.PDLaunch{Mode: "vllm-mooncake", Role: "decode"}
	plan, err := PlanLaunch(t.Context(), st, storeNetworks(st), req)
	if err != nil {
		t.Fatal(err)
	}
	reason := plan.Output.Result.Message
	if plan.Output.Result.OK || reason.Code != scheduler.ReasonPDMooncakeImageUnsupported || reason.Params["image"] != ref || reason.Params["mode"] != req.PD.Mode {
		t.Fatalf("expected an actionable refusal for an existing deployment, got %+v", reason)
	}
}

func TestPlanLaunchAdmitsDeclaredNativeMemoryOnAscend(t *testing.T) {
	const ref = "registry.example/vllm:declared-memory"
	st, model, node := kvImageFixture(t, "ascend", store.Image{
		ImageRef: ref, Framework: "cann", KVMemoryTier: "supported", KVDiskTier: "unsupported",
	}, "6.8.0")
	node.GPUs = []store.GPU{{Index: 0, MemoryTotal: 64 << 30, Vendor: "ascend", ArchID: "910B4"}}
	req := kvImageRequest(model, node, ref, deploy.LaunchConfig{KVOffloadingSize: 8})
	plan, err := PlanLaunch(context.Background(), st, storeNetworks(st), req)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(plan.Profile.QuickFormKeys, "kv_offloading_size") || slices.Contains(plan.Profile.QuickFormKeys, "kv_disk_offload") {
		t.Fatalf("unexpected tier keys in %v", plan.Profile.QuickFormKeys)
	}
	if !slices.Contains(plan.Resolved.Argv, "--kv-offloading-size") || !slices.Contains(plan.Resolved.Argv, "native") {
		t.Fatalf("missing native memory offload in %v", plan.Resolved.Argv)
	}
}

// The engine and vendor must come from the same declaration as the tier,
// even when a private mirror resolves to a different local catalog row.
func TestImageKVOffloadUsesOfficialIdentityForPinnedAliases(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	pin := "mirror.example/team/vllm@" + digest
	st, _, _ := kvImageFixture(t, "ascend-pin", store.Image{
		ImageRef: "registry.example/vllm:ascend", RegistryDigest: digest, Framework: "cann", KVMemoryTier: "supported",
	}, "6.8.0")
	check := func() {
		t.Helper()
		got := ImageKVOffloadOf(st, pin)
		if got.Image != pin || got.Engine != "vllm" || got.Vendor != "ascend" || got.MemoryTier != "supported" {
			t.Fatalf("pinned KV declaration = %+v, want official Ascend vLLM memory support", got)
		}
	}
	check()
	if _, err := st.UpsertImage(&store.Image{
		ImageRef: "mirror.example/team/vllm:r1", Source: "custom", Engine: "sglang", Framework: "cuda", Enabled: true,
		RegistrySources: fmt.Sprintf(`[%q]`, pin),
	}); err != nil {
		t.Fatal(err)
	}
	if row, err := st.ResolveImageRef(pin); err != nil || row.Source != "custom" {
		t.Fatalf("expected a custom alias for the pin, got %+v, %v", row, err)
	}
	check()
}
