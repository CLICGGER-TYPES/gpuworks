package planning

import (
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/pkg/topoparse"
)

// threePlusOne is four PCIe cards, three under CPU 0 and one under CPU 1.
const threePlusOne = "\tGPU0\tGPU1\tGPU2\tGPU3\tCPU Affinity\tNUMA Affinity\n" +
	"GPU0\t X \tPIX\tNODE\tSYS\t0-111\t0\n" +
	"GPU1\tPIX\t X \tNODE\tSYS\t0-111\t0\n" +
	"GPU2\tNODE\tNODE\t X \tSYS\t0-111\t0\n" +
	"GPU3\tSYS\tSYS\tSYS\t X \t112-223\t1\n"

func planOn(gpus ...int) scheduler.Result {
	return scheduler.Result{OK: true, Plan: &scheduler.Plan{GPUIndexes: gpus, TP: len(gpus)}}
}

func TestCrossCPUWarningsNameTheCardsAndPairs(t *testing.T) {
	topo, err := topoparse.ParseMatrix(threePlusOne)
	if err != nil {
		t.Fatal(err)
	}
	got := crossCPUWarnings(topo, parallelism.Spec{}, planOn(0, 1, 2, 3))
	want := []messages.Warning{{Code: messages.WarningPlanningGPUsCrossCPU, Params: map[string]any{
		"gpus": "0, 1, 2, 3", "numa": "NUMA 0: 0, 1, 2; NUMA 1: 3", "pairs": "0–3, 1–3, 2–3", "pair_count": 3,
	}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("warnings\n got %#v\nwant %#v", got, want)
	}
	// A stated TP 2 × PP 2 shares the model the same way.
	if got := crossCPUWarnings(topo, parallelism.Spec{TP: 2, PP: 2}, planOn(0, 1, 2, 3)); len(got) != 1 {
		t.Fatalf("TP2×PP2 warnings = %v", got)
	}
}

func TestCrossCPUWarningsStaySilent(t *testing.T) {
	topo, err := topoparse.ParseMatrix(threePlusOne)
	if err != nil {
		t.Fatal(err)
	}
	// ppu-smi prints SYS for cards of one CPU that have no direct link.
	sysWithinCPU, err := topoparse.ParseMatrix("\tPPU0\tPPU1\tPPU2\tCPU Affinity\tNUMA Affinity\n" +
		"PPU0\tX\tSYS\tSYS\t0-47\t0-1\nPPU1\tSYS\tX\tSYS\t0-47\t0-1\nPPU2\tSYS\tSYS\tX\t48-95\t2-3\n")
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		topo     *topoparse.Topology
		parallel parallelism.Spec
		result   scheduler.Result
	}{
		"cards of one CPU":            {topo, parallelism.Spec{}, planOn(0, 1, 2)},
		"SYS under one CPU":           {sysWithinCPU, parallelism.Spec{}, planOn(0, 1)},
		"one card":                    {topo, parallelism.Spec{}, planOn(3)},
		"replicas that share nothing": {topo, parallelism.Spec{TP: 1, DP: 4}, planOn(0, 1, 2, 3)},
		"refused plan":                {topo, parallelism.Spec{}, scheduler.Result{OK: false}},
		"no topology reported":        {nil, parallelism.Spec{}, planOn(0, 1, 2, 3)},
	}
	for name, c := range cases {
		if got := crossCPUWarnings(c.topo, c.parallel, c.result); got != nil {
			t.Errorf("%s: warnings = %v", name, got)
		}
	}
}
