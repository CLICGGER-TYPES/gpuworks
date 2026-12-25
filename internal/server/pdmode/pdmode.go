// Package pdmode is the catalog of PD (prefill/decode) disaggregation modes:
// the one place that says which roles a mode has, how its KV connector names
// them, how the gateway hands a request from one role to the other, and which
// pairing rules the two roles must satisfy (ADR 0028). Placement validation,
// launch assembly, the controller and the gateway all read these declarations
// instead of writing the rules down again.
//
// It is a leaf package: it imports only other leaves (engine and vendor
// names, product error codes) and does no I/O.
package pdmode

import (
	"cmp"
	"fmt"
	"sort"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Role names. A role is a string on the instance row, so a later mode may add
// an auxiliary role without a schema change; these are the two every mode so
// far has.
const (
	RolePrefill = "prefill"
	RoleDecode  = "decode"
)

// MaxUnitsPerRole bounds the instances of one role, matching the replica
// ceiling of an ordinary deployment.
const MaxUnitsPerRole = 32

// Fallback is what the gateway does when no prefill instance can take a
// request. Which ones a mode allows, and its default, is Mode.Fallbacks.
const (
	// FallbackDecode sends the request to a decode instance, which then
	// computes the prefill itself. It is the default where the decoder can.
	FallbackDecode = "decode"
	// FallbackFail answers with a retryable 503 instead.
	FallbackFail = "fail"
)

// KV load failure policies: what a decode engine does when pulling the KV
// from the prefill instance fails after the handoff. Which ones a mode's
// engine takes, and its default, is Mode.KVLoadFailures.
const (
	KVLoadFail      = "fail"
	KVLoadRecompute = "recompute"
)

// Wire is how the gateway hands a request from prefill to decode.
type Wire string

const (
	// WireSequential sends the request to the prefill instance first, with
	// one output token and a marker asking it to keep the KV for a remote
	// decoder, then forwards the kv_transfer_params it returns to the decode
	// instance, which pulls the KV itself.
	WireSequential Wire = "sequential"
	// WireConcurrent sends the same request to both instances at once, both
	// carrying a bootstrap address (the prefill instance's bootstrap server)
	// and a room number that pairs them; the decode instance's answer is the
	// client's (SGLang).
	WireConcurrent Wire = "concurrent"
)

// TPRule constrains the tensor parallel degrees of the two roles.
type TPRule string

const (
	// TPDecodeAtLeastPrefill requires decode TP >= prefill TP (NIXL).
	TPDecodeAtLeastPrefill TPRule = "decode_at_least_prefill"
	// TPPrefillAtLeastDecode requires prefill TP >= decode TP (vllm-ascend's
	// Mooncake connector gathers one decode rank's KV from several prefill
	// ranks, the reverse of NIXL).
	TPPrefillAtLeastDecode TPRule = "prefill_at_least_decode"
	// TPEqual requires both roles to use the same TP. No mode declares it at
	// present; it stays for a mode found to need it.
	TPEqual TPRule = "equal"
	// TPAny leaves the pairing to the engine, so the platform refuses no
	// layout it has not seen fail. SGLang pairs the roles by their attention
	// TP (TP divided by the attention DP and CP degrees, which the platform
	// does not see) and handles unequal widths in both directions; a pairing
	// an engine cannot handle fails the instance's start or its first
	// handoff, and its log says why.
	TPAny TPRule = "any"
)

// SideChannel is how an instance tells its peers where it is.
type SideChannel string

const (
	// SideChannelNIXL sets vLLM's NIXL side channel host and port.
	SideChannelNIXL SideChannel = "nixl"
	// SideChannelHostIP makes the connector read the node address from the
	// mode's AddressEnv (vLLM's get_ip honours VLLM_HOST_IP).
	SideChannelHostIP SideChannel = "host_ip"
)

// Transport is what carries the KV between the roles.
type Transport string

const (
	// TransportUCX is UCX under NIXL: the host network, so the UCX device
	// rules apply (network device, RDMA transports, bridge switch).
	TransportUCX Transport = "ucx"
	// TransportHCCL is the NPUs' own RoCE ports: across hosts it needs an
	// accelerator RDMA network, and the host network only for the handshake.
	TransportHCCL Transport = "hccl"
	// TransportIPC is a card-to-card copy inside one host (Mooncake's NVLink
	// transport with legacy IPC handles): no network carries the KV, so both
	// roles must run on the same node (Mode.SameNode).
	TransportIPC Transport = "ipc"
	// TransportMooncakeRDMA is Mooncake's RDMA transport between the hosts'
	// RDMA NICs: the group shares a host RDMA network, and the NIC registers
	// the cards' memory, which needs the vendor's peer-memory kernel module
	// on every node (Mode.PeerMemory).
	TransportMooncakeRDMA Transport = "mooncake_rdma"
	// TransportMooncake is the Mooncake transfer engine on whatever host
	// network the group shares: RDMA on a host RDMA network, TCP on any other,
	// which the launch chooses (mooncake_protocol).
	TransportMooncake Transport = "mooncake"
)

// OnHostNetwork reports whether the transport drives host network devices
// (UCX, Mooncake), so the KV cannot ride an accelerator network.
func (t Transport) OnHostNetwork() bool {
	return t == TransportUCX || t == TransportMooncake || t == TransportMooncakeRDMA
}

// MooncakeBootstrap reports whether the transport is Mooncake's, whose vLLM
// connector serves the prefill's handshake from a bootstrap server.
func (t Transport) MooncakeBootstrap() bool {
	return t == TransportMooncake || t == TransportMooncakeRDMA
}

// Mode is one PD recipe.
type Mode struct {
	Name   string
	Engine string
	// legacyName is accepted for existing placements and catalog packages.
	legacyName  string
	pickerOrder int
	// Vendors are the accelerator vendors the mode is declared for.
	Vendors []string
	// SameVendor is a pairing rule between the two roles.
	SameVendor bool
	// Roles lists the roles in the order the gateway picks them: decode first
	// so a later conditional disaggregation can look at the decoder's cache.
	Roles []string
	// Connector is the engine's KV connector class and ConnectorRoles maps a
	// role to the connector's own role value.
	Connector      string
	ConnectorRoles map[string]string
	Wire           Wire
	TP             TPRule
	// TwoStagePaths are the request paths the gateway disaggregates; every
	// other path goes to a decode instance directly.
	TwoStagePaths []string
	// TransferMetricsRole is the role whose KV transfer counters are
	// meaningful: NIXL is pulled by the decoder, so the prefill side stays 0.
	TransferMetricsRole string
	// TransferBytesMetric is the Prometheus family on that role that counts
	// transferred bytes (a histogram's _sum); empty when the engine exposes
	// none, and a handoff is then confirmed by its answer alone.
	TransferBytesMetric string
	// VerifiedVersions is the engine version range the mode was verified on.
	// Launching outside it is allowed and only warned about.
	VerifiedVersions string
	// ScalableToZero lists the roles a running deployment may shrink to no
	// instances: without prefill instances every request is decoded alone,
	// which the decoder can do (plan D14). A deployment is still created
	// with every role.
	ScalableToZero []string
	// DecodeServesAlone reports whether a decode instance can answer a
	// request with no prefill instance involved (it then computes the
	// prefill itself). Without it there is no fallback: a request no prefill
	// instance can take is answered with a retryable 503.
	DecodeServesAlone bool
	// KVLoadFailures are the KV load failure policies the engine takes, the
	// default first; none when the engine has no such setting.
	KVLoadFailures []string
	// ExtraPortsPerTP and ExtraPorts size each role's block of ports beyond
	// the API port: per TP rank (NIXL side channels) or fixed (a bootstrap
	// server).
	ExtraPortsPerTP map[string]int
	ExtraPortsFixed map[string]int
	// Unverified marks a mode no release has been verified on real hardware;
	// evaluation warns about it.
	Unverified bool

	// SideChannel is how an instance tells peers where it is.
	SideChannel SideChannel
	// AddressEnv are variables set to the instance's node address and
	// InterfaceEnv to the network interface holding it (HCCL handshakes).
	AddressEnv   []string
	InterfaceEnv []string
	// Env is fixed environment every instance of the mode needs; a template
	// or the deployment may still set another value.
	Env map[string]string
	// Transport is what carries the KV.
	Transport Transport
	// RequiresMooncake covers the transfer engine even when bootstrap uses HCCL or IPC.
	RequiresMooncake bool
	// RequiresPDIPC requires image support for same-host PD over IPC.
	RequiresPDIPC bool
	// ConnectorPortKey names the connector config field that takes the base
	// of the instance's extra port band (vllm-ascend's kv_port), and
	// ConnectorParallelism puts both roles' tp/dp into the connector config.
	ConnectorPortKey     string
	ConnectorParallelism bool
	// SameNode requires every instance of the deployment on one node: the
	// transport cannot reach another host.
	SameNode bool
	// RuntimeFeature is the vendor capability required on each role’s runtime.
	RuntimeFeature accelerator.RuntimeFeature
	// DecodeDPPorts reserves SGLang's rendezvous and adjacent ZMQ sockets
	// for a single-host decoder, including the per-DP-rank Rust slots.
	DecodeDPPorts bool
	// EngineArgs are engine flags every instance of the mode needs; a flag a
	// template or the deployment already states keeps its value.
	EngineArgs []string
	// PeerMemory names the kernel module that lets the RDMA NIC register the
	// cards' memory (accelerator.PeerMemoryModule); a node without it loaded
	// cannot run the mode, and placement says so.
	PeerMemory bool
	// ConnectorExtra is fixed kv_connector_extra_config for the mode's
	// connector (vLLM), merged under what the launch composes.
	ConnectorExtra map[string]any
	// SynthesizedHandoff is a sequential mode whose prefill answer carries no
	// kv_transfer_params (vLLM's MooncakeConnector): the gateway gives the
	// prefill copy a transfer id and composes the decoder's params itself,
	// naming the prefill instance by its bootstrap server and the engine id
	// its workers registered there. The engine id is read from that server,
	// not pinned at launch: the decoder caches a prefill's worker addresses
	// by engine id, so a prefill restarted on the same port under the same id
	// would be pulled from at its dead workers' addresses (measured: every
	// handoff then failed after 540 s).
	SynthesizedHandoff bool
	// FirstRequestCompiles: the engine compiles kernels for each new request
	// shape, so the first request after a start takes minutes (measured on
	// PPU SGLang: 188–198 s, the rest under a second). The deploy form says
	// so; the gateway waits as for any slow answer.
	FirstRequestCompiles bool
	// HybridKVCacheManager: a model with recurrent layers (gated delta net,
	// Mamba; modelconfig.Config.HasRecurrentLayers) runs under the mode only
	// with vLLM's hybrid KV cache manager on, which vLLM turns off whenever a
	// KV connector is configured unless told otherwise. Without it the
	// layers' KV specs cannot be unified and the engine fails to start.
	HybridKVCacheManager bool
	// DecodePipelineMatchesOrOne is SGLang's pipeline pairing rule: the
	// decoder's PP equals the prefill's or is 1 (each decode rank then pulls
	// from every prefill PP stage). The platform sees both roles' PP, so it
	// refuses another pairing up front instead of at the decoder's start.
	DecodePipelineMatchesOrOne bool
}

// MasterPorts sizes the block starting at --dist-init-addr. In SGLang
// 0.5.21 PortArgs uses the six ports above it and up to DP more for the
// Rust frontend. With DP attention, DP divides TP.
func (m Mode) MasterPorts(role string, tp int, multiNode bool) int {
	if m.DecodeDPPorts && role == RoleDecode {
		return 1 + 6 + max(1, tp)
	}
	if multiNode {
		return 1
	}
	return 0
}

// compat: until v26.12 PD mode IDs on older clients, imported templates and stored deployments.
// Migrate persisted IDs before retiring the aliases.
var legacyNames = func() map[string]string {
	aliases := make(map[string]string)
	for name, mode := range modes {
		if mode.legacyName != "" {
			aliases[mode.legacyName] = name
		}
	}
	return aliases
}()

// CanonicalName resolves a legacy mode ID, leaving unknown IDs for validation.
func CanonicalName(name string) string {
	return cmp.Or(legacyNames[name], name)
}

// Lookup resolves a canonical mode or a legacy ID.
func Lookup(name string) (Mode, bool) {
	mode, ok := modes[CanonicalName(name)]
	return mode, ok
}

// Names lists the canonical mode IDs, sorted.
func Names() []string {
	out := make([]string, 0, len(modes))
	for name := range modes {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// AcceptedNames lists the mode IDs accepted in input, including legacy IDs.
func AcceptedNames() []string {
	out := Names()
	for name := range legacyNames {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// ForEngine lists the canonical IDs in picker order, independent of retired IDs.
func ForEngine(engine string) []string {
	var out []string
	for name, mode := range modes {
		if mode.Engine == engine {
			out = append(out, name)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		left, right := modes[out[i]], modes[out[j]]
		return cmp.Or(cmp.Compare(left.pickerOrder, right.pickerOrder), cmp.Compare(left.Name, right.Name)) < 0
	})
	return out
}

// HasRole reports whether the mode declares this role.
func (m Mode) HasRole(role string) bool {
	return contains(m.Roles, role)
}

// MayBeEmpty reports whether a running deployment may have no instance of
// this role.
func (m Mode) MayBeEmpty(role string) bool {
	return contains(m.ScalableToZero, role)
}

// SupportsVendor reports whether the mode is declared for this vendor.
func (m Mode) SupportsVendor(vendor string) bool {
	return contains(m.Vendors, vendor)
}

// CheckTP validates the two roles' tensor parallel degrees against the mode's
// direction rule; the error is a product error naming the rule.
func (m Mode) CheckTP(prefill, decode int) error {
	params := map[string]any{"mode": m.Name, "prefill": prefill, "decode": decode}
	switch m.TP {
	case TPDecodeAtLeastPrefill:
		if decode < prefill {
			return messages.NewProductError(messages.ErrorPDTPDirection, fmt.Sprintf("%s needs decode TP >= prefill TP, got prefill %d and decode %d", m.Name, prefill, decode), params)
		}
	case TPPrefillAtLeastDecode:
		if prefill < decode {
			return messages.NewProductError(messages.ErrorPDTPPrefillAtLeastDecode, fmt.Sprintf("%s needs prefill TP >= decode TP, got prefill %d and decode %d", m.Name, prefill, decode), params)
		}
	case TPEqual:
		if decode != prefill {
			return messages.NewProductError(messages.ErrorPDTPEqual, fmt.Sprintf("%s needs the same TP on both roles, got prefill %d and decode %d", m.Name, prefill, decode), params)
		}
	}
	return nil
}

// CheckPP validates the two roles' pipeline parallel degrees against the
// mode's pipeline rule; a degree below 1 means 1.
func (m Mode) CheckPP(prefill, decode int) error {
	prefill, decode = max(prefill, 1), max(decode, 1)
	if m.DecodePipelineMatchesOrOne && decode != 1 && decode != prefill {
		return messages.NewProductError(messages.ErrorPDPPDecodeMismatch, fmt.Sprintf("%s needs decode PP equal to prefill PP or 1, got prefill %d and decode %d", m.Name, prefill, decode), map[string]any{"mode": m.Name, "prefill": prefill, "decode": decode})
	}
	return nil
}

// ExtraPorts is how many consecutive ports beyond the API port one instance
// of a role with this TP listens on: NIXL offsets a worker's side channel by
// its rank, so a TP group needs TP of them; a bootstrap server needs one.
func (m Mode) ExtraPorts(role string, tp int) int {
	if tp < 1 {
		tp = 1
	}
	return m.ExtraPortsPerTP[role]*tp + m.ExtraPortsFixed[role]
}

// TwoStage reports whether a request path is disaggregated.
func (m Mode) TwoStage(path string) bool {
	return contains(m.TwoStagePaths, path)
}

// ConnectorRole is the connector's role value for a PD role.
func (m Mode) ConnectorRole(role string) string {
	return m.ConnectorRoles[role]
}

// Policies are the gateway and engine failure choices carried by a saved PD template.
type Policies struct {
	Fallback      string `json:"fallback,omitempty" yaml:"fallback,omitempty"`
	KVLoadFailure string `json:"kv_load_failure,omitempty" yaml:"kv_load_failure,omitempty"`
}

// Fallbacks lists the gateway fallbacks the mode allows, its default first:
// a mode whose decoder serves alone may fall back to it, any mode may fail.
func (m Mode) Fallbacks() []string {
	if m.DecodeServesAlone {
		return []string{FallbackDecode, FallbackFail}
	}
	return []string{FallbackFail}
}

// EffectiveFallback is the fallback a placement's value means: empty is the
// mode's default.
func (m Mode) EffectiveFallback(value string) string {
	if value == "" {
		return m.Fallbacks()[0]
	}
	return value
}

// ValidFallback reports whether the mode allows a fallback value; empty
// means the default.
func (m Mode) ValidFallback(value string) bool {
	return value == "" || contains(m.Fallbacks(), value)
}

// EffectiveKVLoadFailure is the policy a placement's value means: empty is
// the mode's default, and a mode whose engine has no such setting has none.
func (m Mode) EffectiveKVLoadFailure(value string) string {
	if value == "" && len(m.KVLoadFailures) > 0 {
		return m.KVLoadFailures[0]
	}
	return value
}

// ValidKVLoadFailure reports whether the mode's engine takes a policy value;
// empty means the default.
func (m Mode) ValidKVLoadFailure(value string) bool {
	return value == "" || contains(m.KVLoadFailures, value)
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}
