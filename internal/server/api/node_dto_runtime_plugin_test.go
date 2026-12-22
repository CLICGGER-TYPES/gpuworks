package api

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestNodeDTOPopulatesOptionalPluginNameOnlyWhenLegacyAgentReportsBlocked(t *testing.T) {
	unblocked := nodeDTO(&store.Node{
		UUID:          "ascend-runc",
		GPUVendor:     accelerator.VendorAscend,
		RuntimeDriver: accelerator.RuntimeDocker,
	}, false, store.NodeHold{})
	if unblocked.RuntimeGPUPlugin != "" {
		t.Fatalf("unblocked Ascend Docker node RuntimeGPUPlugin = %q, want empty", unblocked.RuntimeGPUPlugin)
	}

	legacyBlocked := nodeDTO(&store.Node{
		UUID:              "ascend-old-agent",
		GPUVendor:         accelerator.VendorAscend,
		RuntimeDriver:     accelerator.RuntimeDocker,
		RuntimeGPUBlocked: accelerator.RuntimeGPUBlockedPluginMissing,
	}, false, store.NodeHold{})
	if legacyBlocked.RuntimeGPUPlugin != accelerator.PluginAscendDockerRuntime {
		t.Fatalf("legacy blocked Ascend Docker node RuntimeGPUPlugin = %q, want %q", legacyBlocked.RuntimeGPUPlugin, accelerator.PluginAscendDockerRuntime)
	}
}
