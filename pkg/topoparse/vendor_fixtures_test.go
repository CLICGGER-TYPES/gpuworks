package topoparse

import (
	"os"
	"reflect"
	"testing"
)

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// xpu-smi-topo-p800.txt is `xpu-smi topo -m` captured on a two-card Kunlun
// P800 host (2026-12-08): an ANSI-underlined, tab-indented header of XPU#
// columns and an NVIDIA-style legend that adds XL (XPULink).
func TestParseAutoKunlunXPUTopology(t *testing.T) {
	topo, err := ParseAuto(readFixture(t, "xpu-smi-topo-p800.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(topo.GPUs) != 2 || topo.GPUs[0].Index != 0 || topo.GPUs[1].Index != 1 {
		t.Fatalf("GPUs = %+v", topo.GPUs)
	}
	for _, g := range topo.GPUs {
		if g.CPUAffinity != "0-15,32-47" || g.NUMANode != 0 {
			t.Fatalf("GPU %d affinity = %q numa %d", g.Index, g.CPUAffinity, g.NUMANode)
		}
	}
	if got := topo.Matrix[0][1]; got.Raw != "NODE" || got.Class != LinkNODE {
		t.Fatalf("link 0-1 = %+v", got)
	}
	if got := topo.Matrix[1][1]; got.Class != LinkSelf {
		t.Fatalf("diagonal = %+v", got)
	}
	if !reflect.DeepEqual(topo.NUMAGroups, map[int][]int{0: {0, 1}}) {
		t.Fatalf("NUMAGroups = %v", topo.NUMAGroups)
	}
	if len(topo.FastCliques) != 0 {
		t.Fatalf("PCIe-only cards formed a fast clique: %v", topo.FastCliques)
	}
}

func TestParseAutoKunlunXPULinkIsFast(t *testing.T) {
	raw := "\tXPU0\tXPU1\tXPU2\tCPU Affinity\tNUMA Affinity\n" +
		"XPU0\t X \tXL\tSYS\t0-15\t0\n" +
		"XPU1\tXL\t X \tSYS\t0-15\t0\n" +
		"XPU2\tSYS\tSYS\t X \t16-31\t1\n"
	topo, err := ParseAuto(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(topo.FastCliques, [][]int{{0, 1}}) {
		t.Fatalf("FastCliques = %v", topo.FastCliques)
	}
	if TierOf(topo.Matrix[0][1].Class) != TierFast || TierOf(topo.Matrix[0][2].Class) != TierCrossCPU {
		t.Fatalf("matrix = %+v", topo.Matrix)
	}
}

// hy-smi-showtopo-k100ai.txt is `hy-smi --showtopo` captured on a host with
// two K100_AI cards on PCIe, both on NUMA node 0, that cannot reach each
// other peer-to-peer (2026-12-08). The first table hy-smi prints is
// "Link accessible" (TRUE/FALSE); only "Link Type" is the matrix.
func TestParseAutoHygonShowTopo(t *testing.T) {
	topo, err := ParseAuto(readFixture(t, "hy-smi-showtopo-k100ai.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(topo.GPUs) != 2 || topo.GPUs[0].NUMANode != 0 || topo.GPUs[1].NUMANode != 0 {
		t.Fatalf("GPUs = %+v", topo.GPUs)
	}
	if got := topo.Matrix[0][1]; got.Raw != "PCIE" || got.Class != LinkNODE {
		t.Fatalf("link 0-1 = %+v", got)
	}
	if got := topo.Matrix[0][0]; got.Raw != "X" || got.Class != LinkSelf {
		t.Fatalf("diagonal = %+v", got)
	}
	if !reflect.DeepEqual(topo.NUMAGroups, map[int][]int{0: {0, 1}}) {
		t.Fatalf("NUMAGroups = %v", topo.NUMAGroups)
	}
	if len(topo.FastCliques) != 0 {
		t.Fatalf("FastCliques = %v", topo.FastCliques)
	}
}

func TestParseAutoHygonShowTopoClassesByNUMAAndXGMI(t *testing.T) {
	raw := "=====\nLink Type between HCUs\n" +
		"          HCU[0]    HCU[1]    HCU[2]    \n" +
		"HCU[0]    None      XGMI      PCIE      \n" +
		"HCU[1]    XGMI      None      PCIE      \n" +
		"HCU[2]    PCIE      PCIE      None      \n" +
		"=====\n" +
		"HCU[0]\t\t: (Topology) Numa Node 0\n" +
		"HCU[1]\t\t: (Topology) Numa Node 0\n" +
		"HCU[2]\t\t: (Topology) Numa Node 1\n"
	topo, err := ParseAuto(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(topo.FastCliques, [][]int{{0, 1}}) {
		t.Fatalf("FastCliques = %v", topo.FastCliques)
	}
	if got := topo.Matrix[1][2]; got.Raw != "PCIE" || got.Class != LinkSYS {
		t.Fatalf("cross-NUMA PCIe = %+v", got)
	}
	if !reflect.DeepEqual(topo.SpreadOf(nil).CrossCPUPairs, [][2]int{{0, 2}, {1, 2}}) {
		t.Fatalf("spread = %+v", topo.SpreadOf(nil))
	}
}

func TestParseAutoHygonPCIeWithoutNUMAStaysUnknown(t *testing.T) {
	raw := "Link Type between HCUs\n" +
		"          HCU[0]    HCU[1]\n" +
		"HCU[0]    None      PCIE\n" +
		"HCU[1]    PCIE      None\n"
	topo, err := ParseAuto(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := topo.Matrix[0][1]; got.Class != LinkUnknown || got.Raw != "PCIE" {
		t.Fatalf("link = %+v", got)
	}
	if _, err := ParseAuto("Link Type between HCUs\n=====\n"); err == nil {
		t.Fatal("an empty link type table parsed")
	}
}

// hy-smi-showtopo-bw-8.txt is `hy-smi --showtopo` captured on an SCNet
// notebook with eight BW cards (2026-12-09, driver 6.3.31-V1.5.3.beta): every
// pair is linked through the HSL switches (HSW, one hop, weight 15), and each
// card sits on its own NUMA node.
func TestParseAutoHygonBWSwitchedFabric(t *testing.T) {
	topo, err := ParseAuto(readFixture(t, "hy-smi-showtopo-bw-8.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(topo.GPUs) != 8 {
		t.Fatalf("GPUs = %+v", topo.GPUs)
	}
	wantNUMA := []int{0, 3, 2, 1, 4, 7, 6, 5}
	for i, g := range topo.GPUs {
		if g.Index != i || g.NUMANode != wantNUMA[i] {
			t.Fatalf("GPU %d = %+v, want NUMA %d", i, g, wantNUMA[i])
		}
	}
	if got := topo.Matrix[0][5]; got.Raw != "HSW" || TierOf(got.Class) != TierFast {
		t.Fatalf("link 0-5 = %+v", got)
	}
	if !reflect.DeepEqual(topo.FastCliques, [][]int{{0, 1, 2, 3, 4, 5, 6, 7}}) {
		t.Fatalf("FastCliques = %v", topo.FastCliques)
	}
	if pairs := topo.SpreadOf(nil).CrossCPUPairs; len(pairs) != 0 {
		t.Fatalf("switched cards counted as crossing CPUs: %v", pairs)
	}
}

// mthreads-gmi-topo-s4000-8.txt is `mthreads-gmi topo -m` captured on an
// eight-card MTT S4000 host (2026-12-09, driver 5.2.0-server): two four-card
// PCIe switch groups (MPB) linked within NUMA node 0 (NODE), plus three NICs.
func TestParseAutoMooreThreadsS4000Topology(t *testing.T) {
	topo, err := ParseAuto(readFixture(t, "mthreads-gmi-topo-s4000-8.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(topo.GPUs) != 8 {
		t.Fatalf("GPUs = %+v", topo.GPUs)
	}
	for i, g := range topo.GPUs {
		if g.Index != i || g.CPUAffinity != "0-31,64-95" || g.NUMANode != 0 {
			t.Fatalf("GPU %d = %+v", i, g)
		}
	}
	if got := topo.Matrix[0][1]; got.Raw != "MPB" || got.Class != LinkPXB || TierOf(got.Class) != TierSwitch {
		t.Fatalf("link 0-1 = %+v", got)
	}
	if got := topo.Matrix[0][4]; got.Raw != "NODE" || got.Class != LinkNODE || TierOf(got.Class) != TierHost {
		t.Fatalf("link 0-4 = %+v", got)
	}
	if got := topo.Matrix[7][7]; got.Raw != "X" || got.Class != LinkSelf {
		t.Fatalf("diagonal = %+v", got)
	}
	if !reflect.DeepEqual(topo.NUMAGroups, map[int][]int{0: {0, 1, 2, 3, 4, 5, 6, 7}}) {
		t.Fatalf("NUMAGroups = %v", topo.NUMAGroups)
	}
	if len(topo.FastCliques) != 0 {
		t.Fatalf("PCIe-only S4000 host formed a fast clique: %v", topo.FastCliques)
	}
	if pairs := topo.SpreadOf(nil).CrossCPUPairs; len(pairs) != 0 {
		t.Fatalf("single-NUMA host counted as crossing CPUs: %v", pairs)
	}
}

func TestParseAutoMooreThreadsMTLinkAndINTAreFast(t *testing.T) {
	raw := "         GPU0     GPU1     GPU2     GPU3     CPU Affinity   NUMA Affinity\n" +
		"GPU0     X        MT4      SPB      SYS      0-31           0\n" +
		"GPU1     MT4      X        HPB      SYS      0-31           0\n" +
		"GPU2     SPB      HPB      X        INT      32-63          1\n" +
		"GPU3     SYS      SYS      INT      X        32-63          1\n"
	topo, err := ParseAuto(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := topo.Matrix[0][1]; got.Raw != "MT4" || got.Class != LinkNVLink || got.NVLinkBonds != 4 || TierOf(got.Class) != TierFast {
		t.Fatalf("MT4 link = %+v", got)
	}
	if got := topo.Matrix[2][3]; got.Raw != "INT" || got.Class != LinkNVLink || TierOf(got.Class) != TierFast {
		t.Fatalf("INT link = %+v", got)
	}
	if TierOf(topo.Matrix[0][2].Class) != TierSwitch || TierOf(topo.Matrix[1][2].Class) != TierHost || TierOf(topo.Matrix[0][3].Class) != TierCrossCPU {
		t.Fatalf("matrix = %+v", topo.Matrix)
	}
	if !reflect.DeepEqual(topo.FastCliques, [][]int{{0, 1}, {2, 3}}) {
		t.Fatalf("FastCliques = %v", topo.FastCliques)
	}
	if !reflect.DeepEqual(topo.SpreadOf(nil).CrossCPUPairs, [][2]int{{0, 3}, {1, 3}}) {
		t.Fatalf("CrossCPUPairs = %v", topo.SpreadOf(nil).CrossCPUPairs)
	}
}
