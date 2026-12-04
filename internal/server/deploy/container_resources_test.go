package deploy

import (
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Each resource takes the first layer that states it: the deployment, then
// the template, then the site default per card; -1 at a layer is an explicit
// "no limit" that stops the layers below it.
func TestResolveContainerResourcesPrecedence(t *testing.T) {
	site := SiteResourceDefault{CPUPerCardMillis: 4000, MemoryPerCardBytes: 32 * gib}
	cases := []struct {
		name       string
		deployment ResourceLayer
		template   ResourceLayer
		site       SiteResourceDefault
		cards      int
		want       *proto.ContainerResources
	}{
		{
			name: "nothing stated anywhere is no limit, and no resources at all",
			want: nil,
		},
		{
			name:  "the site default is per card",
			site:  site,
			cards: 2,
			want:  &proto.ContainerResources{CPUMillis: 8000, MemoryBytes: 64 * gib, CPUSource: proto.ContainerResourceSourceSiteDefault, MemorySource: proto.ContainerResourceSourceSiteDefault},
		},
		{
			name:  "an instance with no card counts as one",
			site:  site,
			cards: 0,
			want:  &proto.ContainerResources{CPUMillis: 4000, MemoryBytes: 32 * gib, CPUSource: proto.ContainerResourceSourceSiteDefault, MemorySource: proto.ContainerResourceSourceSiteDefault},
		},
		{
			name:     "the template wins over the site, resource by resource",
			template: ResourceLayer{MemoryBytes: 96 * gib},
			site:     site,
			cards:    1,
			want:     &proto.ContainerResources{CPUMillis: 4000, MemoryBytes: 96 * gib, CPUSource: proto.ContainerResourceSourceSiteDefault, MemorySource: proto.ContainerResourceSourceTemplate},
		},
		{
			name:       "the deployment wins over the template",
			deployment: ResourceLayer{CPUMillis: 1500, MemoryBytes: 16 * gib},
			template:   ResourceLayer{CPUMillis: 8000, MemoryBytes: 96 * gib},
			site:       site,
			cards:      1,
			want:       &proto.ContainerResources{CPUMillis: 1500, MemoryBytes: 16 * gib, CPUSource: proto.ContainerResourceSourceDeployment, MemorySource: proto.ContainerResourceSourceDeployment},
		},
		{
			name:       "-1 at the deployment stops the template and the site",
			deployment: ResourceLayer{CPUMillis: ResourceNoLimit},
			template:   ResourceLayer{CPUMillis: 8000},
			site:       site,
			cards:      1,
			want:       &proto.ContainerResources{MemoryBytes: 32 * gib, CPUSource: proto.ContainerResourceSourceDeployment, MemorySource: proto.ContainerResourceSourceSiteDefault},
		},
		{
			name:     "-1 at the template stops the site",
			template: ResourceLayer{MemoryBytes: ResourceNoLimit},
			site:     site,
			cards:    1,
			want:     &proto.ContainerResources{CPUMillis: 4000, CPUSource: proto.ContainerResourceSourceSiteDefault, MemorySource: proto.ContainerResourceSourceTemplate},
		},
		{
			name:       "explicit none on both resources leaves no limit and no resources",
			deployment: ResourceLayer{CPUMillis: ResourceNoLimit, MemoryBytes: ResourceNoLimit},
			site:       site,
			cards:      4,
			want:       nil,
		},
		{
			name:  "a site default on one resource only leaves the other unlimited",
			site:  SiteResourceDefault{MemoryPerCardBytes: 8 * gib},
			cards: 3,
			want:  &proto.ContainerResources{MemoryBytes: 24 * gib, CPUSource: proto.ContainerResourceSourceNone, MemorySource: proto.ContainerResourceSourceSiteDefault},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveContainerResources(tc.deployment, tc.template, tc.site, tc.cards)
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Fatalf("resources = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A per-card default multiplied past the largest value saturates instead of
// wrapping into a negative or small limit.
func TestResolveContainerResourcesSaturates(t *testing.T) {
	got := ResolveContainerResources(ResourceLayer{}, ResourceLayer{}, SiteResourceDefault{MemoryPerCardBytes: 1 << 62}, 8)
	if got == nil || got.MemoryBytes <= 0 {
		t.Fatalf("resources = %+v, want a saturated positive limit", got)
	}
}

// A layer states 0 (inherit), -1 (none) or a positive value; anything else
// is refused with a code naming the resource and the value.
func TestValidateResourceLayer(t *testing.T) {
	for _, ok := range []ResourceLayer{{}, {CPUMillis: ResourceNoLimit, MemoryBytes: ResourceNoLimit}, {CPUMillis: 1, MemoryBytes: 1}} {
		if err := ValidateResourceLayer(ok); err != nil {
			t.Fatalf("%+v refused: %v", ok, err)
		}
	}
	for _, c := range []struct {
		layer    ResourceLayer
		resource string
		value    int64
	}{
		{ResourceLayer{CPUMillis: -2}, "cpu_millis", -2},
		{ResourceLayer{MemoryBytes: -5}, "memory_bytes", -5},
	} {
		err := ValidateResourceLayer(c.layer)
		var product *messages.ProductError
		if !errors.As(err, &product) || product.Code() != messages.ErrorContainerLimitInvalid || product.Params()["resource"] != c.resource || product.Params()["value"] != c.value {
			t.Fatalf("%+v: err = %v", c.layer, err)
		}
	}
}

// The memory the engine writes in full (the CPU KV tier and cpu_offload_gb)
// is the floor a limit is refused under. The /dev/shm size already holds the
// tier, so only its headroom, with the engine's process overhead, decides the
// "tight" warning; a CPU limit under the engine's core need is a warning.
func TestContainerResourceChecks(t *testing.T) {
	need := ResourceNeed{KVCPUTierBytes: 40 * gib, CPUOffloadBytes: 8 * gib, ShmBytes: 56 * gib, HostOverheadBytes: 8 * gib, EngineCores: 6}
	cases := []struct {
		name        string
		resources   *proto.ContainerResources
		refused     bool
		warnings    []string
		need        ResourceNeed
		wantFloorGi float64
	}{
		{name: "no limit is never checked", resources: nil},
		{name: "below the tier and the offload is refused", resources: &proto.ContainerResources{MemoryBytes: 47 * gib}, refused: true, wantFloorGi: 48},
		{name: "at the floor starts but is tight", resources: &proto.ContainerResources{MemoryBytes: 48 * gib}, warnings: []string{messages.WarningContainerMemoryLimitTight}},
		// floor 48 + shm headroom 16 + overhead 8 = 72
		{name: "under floor plus headroom plus overhead is tight", resources: &proto.ContainerResources{MemoryBytes: 71 * gib}, warnings: []string{messages.WarningContainerMemoryLimitTight}},
		{name: "room for everything is quiet", resources: &proto.ContainerResources{MemoryBytes: 72 * gib}},
		{name: "fewer cores than the engine needs warns", resources: &proto.ContainerResources{CPUMillis: 5999}, warnings: []string{messages.WarningContainerCPULimitBelowEngineNeed}},
		{name: "enough cores is quiet", resources: &proto.ContainerResources{CPUMillis: 6000}},
		{
			name:      "under --ipc=host the shm size is zero but the tier still counts",
			resources: &proto.ContainerResources{MemoryBytes: 39 * gib},
			need:      ResourceNeed{KVCPUTierBytes: 40 * gib},
			refused:   true, wantFloorGi: 40,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := need
			if tc.need != (ResourceNeed{}) {
				n = tc.need
			}
			warnings, err := ContainerResourceChecks(tc.resources, n)
			var product *messages.ProductError
			if tc.refused {
				if !errors.As(err, &product) || product.Code() != messages.ErrorContainerMemoryLimitBelowLaunchNeed {
					t.Fatalf("err = %v, want %s", err, messages.ErrorContainerMemoryLimitBelowLaunchNeed)
				}
				if product.Params()["need_gib"] != tc.wantFloorGi {
					t.Fatalf("params = %v, want need_gib %v", product.Params(), tc.wantFloorGi)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			var codes []string
			for _, w := range warnings {
				codes = append(codes, w.Code)
			}
			if len(codes) != len(tc.warnings) || (len(codes) > 0 && codes[0] != tc.warnings[0]) {
				t.Fatalf("warnings = %v, want %v", codes, tc.warnings)
			}
		})
	}
}

// The engine's core need is the W10 rule's: API servers, DP ranks and cards,
// plus one with DP; W10 and the CPU limit warning read it from one place.
func TestEngineCoreNeed(t *testing.T) {
	if got := EngineCoreNeed(LaunchConfig{APIServerCount: 1, DP: 2}, 4); got != 8 {
		t.Fatalf("need = %d, want 8", got)
	}
	if got := EngineCoreNeed(LaunchConfig{}, 1); got != 1 {
		t.Fatalf("need = %d, want 1", got)
	}
}
