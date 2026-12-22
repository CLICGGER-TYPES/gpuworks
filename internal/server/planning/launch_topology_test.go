package planning

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestSGLangAttentionSharesTheGuardedTPAllocation(t *testing.T) {
	placement := parallelism.Spec{NNodes: 1, TP: 2, PP: 1, DP: 1}
	launch := deploy.ResolvedLaunch{Argv: []string{"--tp-size", "2", "--dp-size", "2", "--enable-dp-attention"}}
	if err := VerifyRankTopology("sglang", launch, placement, &store.Node{}); err != nil {
		t.Fatal(err)
	}
	launch.Argv = launch.Argv[:4]
	if err := VerifyRankTopology("sglang", launch, placement, &store.Node{}); err == nil {
		t.Fatal("independent data replicas must multiply the allocation")
	}
}
