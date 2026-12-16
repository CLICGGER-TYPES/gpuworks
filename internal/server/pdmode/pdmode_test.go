package pdmode

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestLegacyModeIDsResolveWithoutExtraModes(t *testing.T) {
	for alias, canonical := range map[string]string{
		"vllm-nixl":            "vllm-nixl-ucx",
		"vllm-ascend-mooncake": "vllm-ascend-mooncake-hccl",
		"sglang-nixl":          "sglang-nvidia-nixl-ucx",
		"sglang-ppu-mooncake":  "sglang-ppu-mooncake-rdma",
		"vllm-ppu-mooncake":    "vllm-ppu-mooncake-rdma",

		"sglang-mooncake": "sglang-hygon-mooncake-rdma",
		"sglang-ppu-ipc":  "sglang-ppu-mooncake-ipc",
	} {
		mode, ok := Lookup(alias)
		if !ok || mode.Name != canonical {
			t.Errorf("Lookup(%q) = %q, %v; want %q", alias, mode.Name, ok, canonical)
		}
		if slices.Contains(Names(), alias) || !slices.Contains(Names(), canonical) || !slices.Contains(AcceptedNames(), alias) {
			t.Errorf("mode IDs for %q and %q do not distinguish display from accepted input", alias, canonical)
		}
	}
}

func TestVLLMNixlDeclaration(t *testing.T) {
	mode, ok := Lookup("vllm-nixl-ucx")
	if !ok {
		t.Fatal("vllm-nixl-ucx missing")
	}
	if mode.Roles[0] != RoleDecode || !mode.HasRole(RolePrefill) || mode.HasRole("encode") {
		t.Fatalf("roles = %v", mode.Roles)
	}
	if mode.ConnectorRole(RolePrefill) != "kv_producer" || mode.ConnectorRole(RoleDecode) != "kv_consumer" {
		t.Fatalf("connector roles = %v", mode.ConnectorRoles)
	}
	if !mode.TwoStage("/v1/chat/completions") || !mode.TwoStage("/v1/completions") || mode.TwoStage("/v1/embeddings") {
		t.Fatal("two-stage paths wrong")
	}
	if mode.TransferMetricsRole != RoleDecode {
		t.Fatal("NIXL transfer counters live on the decoder")
	}
	if !mode.SupportsVendor("nvidia") || mode.SupportsVendor("ascend") {
		t.Fatal("vendor list wrong")
	}
}

func TestCheckTP(t *testing.T) {
	nixl, _ := Lookup("vllm-nixl-ucx")
	for _, c := range []struct {
		p, d int
		ok   bool
	}{{1, 1, true}, {1, 4, true}, {4, 2, false}} {
		if err := nixl.CheckTP(c.p, c.d); (err == nil) != c.ok {
			t.Fatalf("CheckTP(%d,%d) = %v", c.p, c.d, err)
		}
	}
	equal := Mode{Name: "x", TP: TPEqual}
	if equal.CheckTP(2, 2) != nil || equal.CheckTP(2, 4) == nil {
		t.Fatal("equal rule")
	}
}

func TestSideChannelPortsAndValues(t *testing.T) {
	nixl, _ := Lookup("vllm-nixl-ucx")
	if nixl.ExtraPorts(RolePrefill, 0) != 1 || nixl.ExtraPorts(RoleDecode, 4) != 4 {
		t.Fatal("side channel block")
	}
	sglang, ok := Lookup("sglang-nvidia-nixl-ucx")
	if !ok || sglang.ExtraPorts(RolePrefill, 4) != 1 || sglang.ExtraPorts(RoleDecode, 4) != 0 {
		t.Fatalf("sglang ports: %+v", sglang)
	}
	if sglang.DecodeServesAlone || sglang.MayBeEmpty(RolePrefill) || !nixl.DecodeServesAlone || sglang.Wire != WireConcurrent {
		t.Fatal("sglang has no decode-only path")
	}
	// Each mode states its own policy values and defaults.
	if !nixl.ValidFallback("") || !nixl.ValidFallback(FallbackDecode) || !nixl.ValidFallback(FallbackFail) || nixl.ValidFallback("drop") {
		t.Fatal("vllm-nixl-ucx fallback values")
	}
	if nixl.EffectiveFallback("") != FallbackDecode || nixl.EffectiveFallback(FallbackFail) != FallbackFail {
		t.Fatal("vllm-nixl-ucx falls back to its decoder by default")
	}
	// A decoder that cannot serve alone has nothing to fall back to.
	if sglang.ValidFallback(FallbackDecode) || !sglang.ValidFallback(FallbackFail) || sglang.EffectiveFallback("") != FallbackFail {
		t.Fatalf("sglang fallbacks = %v", sglang.Fallbacks())
	}
	if !nixl.ValidKVLoadFailure(KVLoadRecompute) || nixl.ValidKVLoadFailure("retry") || nixl.EffectiveKVLoadFailure("") != KVLoadFail {
		t.Fatal("vllm-nixl-ucx kv load failure values")
	}
	// SGLang has no KV load failure setting at all.
	if sglang.ValidKVLoadFailure(KVLoadFail) || !sglang.ValidKVLoadFailure("") || sglang.EffectiveKVLoadFailure("") != "" {
		t.Fatal("sglang kv load failure values")
	}
	if got := strings.Join(ForEngine("vllm"), " "); got != "vllm-ascend-mooncake-hccl vllm-mooncake vllm-nixl-ucx vllm-ppu-mooncake-rdma" {
		t.Fatalf("ForEngine = %v", got)
	}
	if got := strings.Join(ForEngine("sglang"), " "); got != "sglang-hygon-mooncake-rdma sglang-nvidia-nixl-ucx sglang-nvidia-mooncake-rdma sglang-ppu-mooncake-ipc sglang-ppu-mooncake-rdma" {
		t.Fatalf("sglang modes = %v", got)
	}
}

func TestPPUMooncakeDeclarations(t *testing.T) {
	for _, name := range []string{"sglang-ppu-mooncake-rdma", "vllm-ppu-mooncake-rdma"} {
		mode, ok := Lookup(name)
		if !ok || !mode.SupportsVendor("ppu") || mode.SupportsVendor("nvidia") || mode.Unverified {
			t.Fatalf("%s = %+v", name, mode)
		}
		if mode.Transport != TransportMooncakeRDMA || !mode.PeerMemory || mode.ExtraPorts(RolePrefill, 1) != 1 || mode.ExtraPorts(RoleDecode, 1) != 0 {
			t.Fatalf("%s = %+v", name, mode)
		}
	}
	sglang, _ := Lookup("sglang-ppu-mooncake-rdma")
	if sglang.Wire != WireConcurrent || sglang.Connector != "mooncake" || sglang.SynthesizedHandoff {
		t.Fatalf("sglang-ppu-mooncake-rdma = %+v", sglang)
	}
	vllm, _ := Lookup("vllm-ppu-mooncake-rdma")
	if vllm.Wire != WireSequential || vllm.Connector != "MooncakeConnector" || !vllm.SynthesizedHandoff || vllm.ConnectorExtra["mooncake_protocol"] != "rdma" {
		t.Fatalf("vllm-ppu-mooncake-rdma = %+v", vllm)
	}
	if !vllm.Transport.MooncakeBootstrap() || !vllm.Transport.OnHostNetwork() || sglang.Transport.MooncakeBootstrap() != true {
		t.Fatalf("transports: vllm %s sglang %s", vllm.Transport, sglang.Transport)
	}
}

func TestAscendMooncakeDeclaration(t *testing.T) {
	mode, ok := Lookup("vllm-ascend-mooncake-hccl")
	if !ok || !mode.SupportsVendor("ascend") || mode.SupportsVendor("nvidia") || mode.Unverified {
		t.Fatalf("mode = %+v", mode)
	}
	if mode.CheckTP(4, 1) != nil || mode.CheckTP(1, 4) == nil {
		t.Fatal("Mooncake needs prefill TP >= decode TP")
	}
	if mode.Connector != "MooncakeConnectorV1" || mode.ExtraPorts(RoleDecode, 2) != 2 || mode.Transport != "hccl" {
		t.Fatalf("mode = %+v", mode)
	}
}

// sglang-ppu-mooncake-ipc carries the KV card to card inside one PPU host, so it
// needs both roles on one node, the IPC switches of the PPU runner's patches
// and a scheduler that never overlaps a forward pass with a copy.
func TestPPUIPCDeclaration(t *testing.T) {
	mode, ok := Lookup("sglang-ppu-mooncake-ipc")
	if !ok || mode.Engine != "sglang" || !mode.SupportsVendor("ppu") || mode.SupportsVendor("nvidia") || mode.Unverified {
		t.Fatalf("mode = %+v", mode)
	}
	if !mode.SameNode || mode.Transport != TransportIPC || mode.Wire != WireConcurrent || mode.Connector != "mooncake" {
		t.Fatalf("mode = %+v", mode)
	}
	if mode.CheckTP(1, 1) != nil || mode.CheckTP(1, 2) != nil {
		t.Fatal("the TP pairing is the engine's")
	}
	if mode.ExtraPorts(RolePrefill, 1) != 1 || mode.ExtraPorts(RoleDecode, 1) != 0 {
		t.Fatal("the prefill instance needs one bootstrap port")
	}
	for key, want := range map[string]string{"SGLANG_PPU_PD_IPC": "1", "SGLANG_PPU_PD_SERIAL_TRANSFER": "1", "MC_FORCE_MNNVL": "1", "MC_USE_NVLINK_IPC": "1", "SGLANG_ENABLE_HEALTH_ENDPOINT_GENERATION": "0"} {
		if mode.Env[key] != want {
			t.Fatalf("env %s = %q", key, mode.Env[key])
		}
	}
	if len(mode.EngineArgs) != 1 || mode.EngineArgs[0] != "--disable-overlap-schedule" {
		t.Fatalf("engine args = %v", mode.EngineArgs)
	}
	// No other mode is held to one node.
	for _, name := range Names() {
		if other, _ := Lookup(name); name != "sglang-ppu-mooncake-ipc" && other.SameNode {
			t.Fatalf("%s requires one node", name)
		}
	}
}

func TestVLLMMooncakeDeclaration(t *testing.T) {
	mode, ok := Lookup("vllm-mooncake")
	// Verified on hardware: evaluation no longer warns.
	if !ok || !mode.SupportsVendor("hygon") || mode.SupportsVendor("nvidia") || mode.SupportsVendor("ppu") || mode.Unverified {
		t.Fatalf("mode = %+v", mode)
	}
	if mode.Connector != "MooncakeConnector" || mode.ConnectorRole(RolePrefill) != "kv_producer" || mode.ConnectorRole(RoleDecode) != "kv_consumer" {
		t.Fatalf("connector = %s %v", mode.Connector, mode.ConnectorRoles)
	}
	// The prefill instance answers no kv_transfer_params; the gateway names
	// the handoff and finds the prefiller through its bootstrap server, on
	// whatever host network the group shares.
	if mode.Wire != WireSequential || !mode.SynthesizedHandoff || mode.Transport != TransportMooncake || mode.PeerMemory || len(mode.ConnectorExtra) != 0 {
		t.Fatalf("wire %s synthesized %v transport %s", mode.Wire, mode.SynthesizedHandoff, mode.Transport)
	}
	if mode.ExtraPorts(RolePrefill, 4) != 1 || mode.ExtraPorts(RoleDecode, 4) != 0 {
		t.Fatal("one bootstrap port on the prefill instance, none on the decoder")
	}
	if !mode.DecodeServesAlone || !mode.MayBeEmpty(RolePrefill) || mode.EffectiveFallback("") != FallbackDecode || mode.EffectiveKVLoadFailure("") != KVLoadFail {
		t.Fatal("a decoder without kv_transfer_params computes the prefill itself")
	}
	if mode.CheckTP(2, 2) != nil || mode.CheckTP(1, 2) != nil {
		t.Fatal("the TP pairing is the engine's")
	}
	if !TransportMooncake.OnHostNetwork() || !TransportMooncake.MooncakeBootstrap() || !TransportUCX.OnHostNetwork() || TransportUCX.MooncakeBootstrap() || TransportHCCL.OnHostNetwork() || TransportIPC.OnHostNetwork() {
		t.Fatal("host network transports")
	}
}

func TestHygonSGLangMooncakeDeclaration(t *testing.T) {
	mode, ok := Lookup("sglang-hygon-mooncake-rdma")
	if !ok || !mode.SupportsVendor("hygon") || mode.SupportsVendor("nvidia") || mode.SupportsVendor("ppu") || !mode.Unverified {
		t.Fatalf("mode = %+v", mode)
	}
	if mode.Engine != "sglang" || mode.Wire != WireConcurrent || mode.Connector != "mooncake" || mode.Transport != TransportMooncakeRDMA {
		t.Fatalf("mode = %+v", mode)
	}
	if mode.ConnectorRole(RolePrefill) != "prefill" || mode.ConnectorRole(RoleDecode) != "decode" {
		t.Fatalf("connector roles = %v", mode.ConnectorRoles)
	}
	// One bootstrap port, on the prefill only, shared by its ranks.
	if mode.ExtraPorts(RolePrefill, 8) != 1 || mode.ExtraPorts(RoleDecode, 16) != 0 {
		t.Fatalf("ports: prefill %d decode %d", mode.ExtraPorts(RolePrefill, 8), mode.ExtraPorts(RoleDecode, 16))
	}
	// A decoder cannot compute a prefill in disaggregation mode.
	if mode.DecodeServesAlone || mode.MayBeEmpty(RolePrefill) || mode.EffectiveFallback("") != FallbackFail {
		t.Fatalf("fallbacks = %v", mode.Fallbacks())
	}
	if mode.Env["SGLANG_ENABLE_HEALTH_ENDPOINT_GENERATION"] != "0" {
		t.Fatalf("env = %v", mode.Env)
	}
}

func TestAnyTPLeavesPairingToTheEngine(t *testing.T) {
	mode, _ := Lookup("sglang-hygon-mooncake-rdma")
	// The user's layout: prefill TP 8 x PP 2 with CP 8, decode TP 16 with DP
	// 16. Both have attention TP 1, which only the engine can see.
	for _, pair := range [][2]int{{8, 16}, {16, 8}, {1, 1}} {
		if err := mode.CheckTP(pair[0], pair[1]); err != nil {
			t.Fatalf("CheckTP(%d, %d) = %v", pair[0], pair[1], err)
		}
	}
}

func TestDecodePipelinePairing(t *testing.T) {
	mode, _ := Lookup("sglang-hygon-mooncake-rdma")
	for _, ok := range [][2]int{{2, 1}, {2, 2}, {1, 1}, {0, 0}, {4, 0}} {
		if err := mode.CheckPP(ok[0], ok[1]); err != nil {
			t.Fatalf("CheckPP(%d, %d) = %v", ok[0], ok[1], err)
		}
	}
	for _, bad := range [][2]int{{2, 4}, {1, 2}, {4, 2}} {
		err := mode.CheckPP(bad[0], bad[1])
		var product *messages.ProductError
		if !errors.As(err, &product) || product.Code() != messages.ErrorPDPPDecodeMismatch || product.Params()["prefill"] != bad[0] || product.Params()["decode"] != bad[1] {
			t.Fatalf("CheckPP(%d, %d) = %v", bad[0], bad[1], err)
		}
	}
	// A mode without the rule takes any pairing.
	nixl, _ := Lookup("vllm-nixl-ucx")
	if err := nixl.CheckPP(1, 2); err != nil {
		t.Fatalf("vllm-nixl-ucx CheckPP = %v", err)
	}
}

// Modes whose engine pairs unequal TPs itself leave the pairing to it: the
// platform does not stop a pairing it has not seen fail. Only the vLLM
// connectors with a known direction keep a rule.
func TestEnginePairedModesLeaveTPToTheEngine(t *testing.T) {
	for _, name := range []string{"sglang-nvidia-nixl-ucx", "sglang-ppu-mooncake-rdma", "sglang-ppu-mooncake-ipc", "sglang-hygon-mooncake-rdma", "vllm-ppu-mooncake-rdma", "vllm-mooncake"} {
		mode, ok := Lookup(name)
		if !ok || mode.TP != TPAny {
			t.Fatalf("%s TP rule = %q, want %s", name, mode.TP, TPAny)
		}
		for _, pair := range [][2]int{{8, 16}, {16, 8}, {4, 4}} {
			if err := mode.CheckTP(pair[0], pair[1]); err != nil {
				t.Fatalf("%s prefill %d decode %d: %v", name, pair[0], pair[1], err)
			}
		}
	}
	for name, rule := range map[string]TPRule{"vllm-nixl-ucx": TPDecodeAtLeastPrefill, "vllm-ascend-mooncake-hccl": TPPrefillAtLeastDecode} {
		if mode, _ := Lookup(name); mode.TP != rule {
			t.Fatalf("%s TP rule = %q, want %s", name, mode.TP, rule)
		}
	}
}

func TestNVIDIAMooncakeDeclaration(t *testing.T) {
	for _, name := range []string{"sglang-nvidia-mooncake-rdma"} {
		m, ok := Lookup(name)
		if !ok || !m.SupportsVendor("nvidia") || m.SupportsVendor("hygon") || m.Wire != WireConcurrent || m.DecodeServesAlone {
			t.Fatal(m)
		}
		if m.MasterPorts(RoleDecode, 4, false) != 11 || m.MasterPorts(RolePrefill, 4, false) != 0 || m.MasterPorts(RoleDecode, 4, true) != 11 {
			t.Fatal("unexpected SGLang rendezvous reservation", m)
		}
	}
}

func TestPickerOrderIsExplicitForEveryMode(t *testing.T) {
	for name, mode := range modes {
		if mode.pickerOrder <= 0 {
			t.Errorf("%s would sort before explicitly ranked modes", name)
		}
	}
}
