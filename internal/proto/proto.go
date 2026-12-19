// Package proto defines the wire format shared by server (hub) and agent (conn).
//
// Transport: agent dials wss://server/api/v1/agent/connect, the WebSocket
// connection is adapted to an io.ReadWriteCloser and a yamux session is
// layered on top. Both ends are then peers over multiplexed streams.
//
// Every yamux stream begins with a one-line JSON stream header (StreamHeader).
// The ctrl stream then carries newline-delimited Envelope messages (JSON Lines).
package proto

import (
	"encoding/json"
	"time"
)

// Protocol version range this build understands. Hello negotiates the overlap.
const (
	ProtoMin = 1
	ProtoMax = 1
)

// Stream kinds (first-frame stream header).
const (
	StreamCtrl             = "ctrl"               // agent opens; connection-lifetime; bidirectional JSON Lines, incl. metric/log batches
	StreamLogtail          = "logtail"            // server opens on demand
	StreamTunnel           = "tunnel"             // server opens per data-plane request
	StreamPeerRelaySend    = "peer.relay.send"    // server opens; source RPC on data, result on ctrl
	StreamPeerRelayReceive = "peer.relay.receive" // server opens; target-owned receiver only
	StreamModelRead        = "model.read"         // server opens; agent streams a tar archive of a model dir
	StreamModelWrite       = "model.write"        // server opens; agent receives a tar archive into a model dir
	StreamImageRead        = "image.read"         // server opens; agent streams docker save output
	StreamImageWrite       = "image.write"        // server opens; agent receives docker load input
	StreamTerminal         = "terminal"           // server opens; interactive pty, see terminal.go
	// StreamLargeFileRead is a bounded single-file read (header Dst = absolute
	// path on the node). It exists because the server occasionally needs a file
	// that already exists on a node — a tokenizer.json the model directory
	// holds — and neither fs.read_file (a general-purpose reader capped at
	// 512 KiB) nor model.read (a whole-directory tar) is that operation.
	StreamLargeFileRead = "file.large_read"
	// StreamAgentUpgrade carries a replacement agent binary from the server
	// (header Dst = artifact name, Ref = its sha256 hex, Size = its length).
	// The agent answers with one AgentUpgradeStatus JSON line once the binary
	// is verified, then installs it and execs. Pushing over the existing
	// connection is what lets a server_dial node, which cannot reach the
	// server's /dl/ URL, upgrade at all.
	StreamAgentUpgrade = "agent.upgrade"
	// StreamDiagnosticsRead carries a node's part of a diagnostics collection:
	// the agent answers with a tar of its own log (agent.log, agent.log.1)
	// and of the debug session files header Ref names (comma-separated
	// session ids). The agent chooses the files; the server names no path.
	StreamDiagnosticsRead = "diagnostics.read"
	// StreamTelemetry is opened by the agent on the data lane and carries its
	// metric and log batches as JSON Lines envelopes, so the node's bulkiest
	// traffic does not queue ahead of heartbeats and RPC responses on ctrl.
	// Header Ref names the batch type, TMetrics or TLogs: one stream each,
	// so the server holding logs back never holds metrics back. Only used
	// against a server whose hello advertises CapTelemetryStream.
	StreamTelemetry = "telemetry"
)

// LargeFileReadMaxBytes bounds one StreamLargeFileRead transfer. It matches the
// tokenizer loader's own limit, which is the largest single file the server has
// a reason to pull off a node; the agent refuses an oversized file before any
// byte leaves the machine.
const LargeFileReadMaxBytes = 64 << 20

const (
	LaneCtrl = "ctrl"
	LaneData = "data"
)

// LaneFor maps a stream kind to the lane that carries it. Unknown kinds, such
// as one from a newer peer, ride ctrl; every kind this build declares is
// classified explicitly and lane_test.go fails on an unclassified one.
func LaneFor(kind string) string {
	switch kind {
	case StreamPeerRelaySend, StreamPeerRelayReceive, StreamLogtail, StreamTunnel, StreamModelRead, StreamModelWrite, StreamImageRead, StreamImageWrite, StreamLargeFileRead, StreamAgentUpgrade,
		StreamStorageUpload, StreamStorageDownload, StreamDiagnosticsRead, StreamTelemetry, StreamLaneRetire:
		return LaneData
	default:
		return LaneCtrl
	}
}

// Terminal stream targets (StreamHeader.Target).
const (
	TermTargetHost      = "host"      // pty on the agent host
	TermTargetContainer = "container" // pty inside a running container (Ref = container id)
)

// Agent capabilities relevant to terminals, advertised in Hello.Caps.
//
// The two are separate because they became available in different releases and
// depend on different things: the host pty needs only a linux agent, while
// attaching to a running container also needs a runtime that supports it. The
// server refuses a target whose capability is absent rather than opening a
// session that can only fail.
const (
	CapWebterm          = "webterm"           // host pty
	CapWebtermContainer = "webterm.container" // exec into a running container
	// CapWebtermContainerUdocker is intentionally separate from the generic
	// container capability. udocker opens a controlled shell by starting a fresh
	// proot invocation with the tracked workload context; it is not an attach to
	// the model process.
	CapWebtermContainerUdocker = "webterm.container.udocker"
	CapBench                   = "bench" // embedded Go benchmark engine
	// Benchmark engine features newer than CapBench. An older engine ignores
	// the search fields they read: warmup_requests (CapBenchWarmup),
	// request_rates and the other open-loop fields (CapBenchArrival), and the
	// min_interactivity SLA floor (CapBenchInteractivity).
	CapBenchWarmup        = "bench.warmup"
	CapBenchArrival       = "bench.arrival"
	CapBenchInteractivity = "bench.interactivity"
	// CapBenchEvidence supports versioned request/session facts and the
	// min_session_completion constraint. Older engines ignore that floor.
	CapBenchEvidence = "bench.evidence"
	// CapBenchRequestTimeout applies the search document's request_timeout_s.
	// Older engines bound every request by a fixed five minutes.
	CapBenchRequestTimeout = "bench.request_timeout"
	// CapUpgradePush: the agent accepts StreamAgentUpgrade. Older agents only
	// upgrade by pulling /dl/ after the agent.upgrade RPC.
	CapUpgradePush = "upgrade.push"
	// CapKubeBinaryUpgrade: an agent of a Kubernetes DaemonSet that runs from
	// a binary on the node's state directory, so its upgrade replaces the
	// binary like any agent's. Without it the DaemonSet's image is changed.
	CapKubeBinaryUpgrade = "upgrade.kube_binary"
	// CapImagePullCandidates: image.pull accepts the whole candidate list and
	// the agent walks it itself.
	CapImagePullCandidates = "image.pull.candidates"
	// CapNetworkUpdate accepts network-only state.update without a full replay.
	CapNetworkUpdate = "state.update.network"
	// CapConnectionDiagnostics serves a lightweight connection snapshot over ctrl.
	CapConnectionDiagnostics = "node.connection_diagnostics"
	// CapPeerRelayV1 accepts transfer-scoped peer TLS relay streams on data.
	CapPeerRelayV1 = "peer.relay.v1"
	// CapLaunchNameVerbatim: a host-process launch keeps the value of
	// --served-model-name as written instead of translating it as a path.
	// An older host-process agent turns "--served-model-name /model" into
	// the model's host path, so the server names a launch with no alias
	// only on an agent that advertises this.
	CapLaunchNameVerbatim = "launch.name_verbatim"
	// CapLaunchResourceLimits: the agent's runtime enforces a launch's
	// container CPU and memory limits (ResolvedLaunch.Resources, ADR 0121). An
	// agent without it says why in Hello.ResourceLimitsUnavailable.
	CapLaunchResourceLimits = "launch.resource_limits"
	// CapHealthProbeResponds: the agent reads a launch's HealthProbe, so a
	// launch that takes any answer below 500 as ready is not held to 200.
	CapHealthProbeResponds = "launch.health_probe_responds"
	// CapSleepOrderGen: the agent echoes InstanceDesiredState.SleepGen in
	// InstanceStatus.SleepGen so the server's ledger counts a sleep report as
	// landed only when it answers the current sleep/wake command generation.
	CapSleepOrderGen = "instance.sleep_order_gen"
)

// HealthProbeResponds is the ResolvedLaunch.HealthProbe that takes any HTTP
// answer below 500 from the health path as ready: a service without a health
// endpoint of its own is ready once it answers at all.
const HealthProbeResponds = "responds"

// HealthAnswerReady reports whether a health answer with status shows the
// engine ready under probe.
func HealthAnswerReady(probe string, status int) bool {
	if probe == HealthProbeResponds {
		return status >= 200 && status < 500
	}
	return status == 200
}

// Server capabilities, advertised in the server's Hello.Caps.
const (
	// CapTelemetryStream: the server accepts agent-opened StreamTelemetry
	// streams on the data lane.
	CapTelemetryStream = "telemetry.stream"
	// CapInstanceCardRebind: the server rebinds an instance to the cards an
	// InstanceStatus.GPUIdents names. A node whose cards are handed out by an
	// allocator outside the platform (Slurm) learns which cards an instance
	// got only after asking for them; without this capability the agent
	// returns cards other than the ones placed and fails the start.
	CapInstanceCardRebind = "instance.card_rebind"
	// CapCtrlLiveness: the server is a cluster member where dual-lane
	// agent_dial control connections should run fast yamux ping liveness
	// (1 s interval / 5 s timeout) to recover from silent VIP-drift blackholes
	// within seconds (GWKS-980). Single servers omit it so WAN agents stay on
	// standard yamux keepalive.
	CapCtrlLiveness = "ctrl.liveness"
)

// StreamHeader is the first line written on every yamux stream.
type StreamHeader struct {
	Kind string `json:"kind"`
	// Tunnel-only: destination address on the agent host, e.g. 127.0.0.1:38000.
	Dst string `json:"dst,omitempty"`
	// Logtail: instance/container identifier.
	// Terminal: container id when Target is TermTargetContainer.
	// Peer relay receive: active transfer ID.
	Ref string `json:"ref,omitempty"`
	// Terminal: host | container. Peer relay receive: model | image.
	Target string `json:"target,omitempty"`
	// Terminal-only: initial window size. Carried in the header so the shell
	// starts at the right size instead of drawing one frame at 80x24 before the
	// first resize frame lands.
	Rows uint16 `json:"rows,omitempty"`
	Cols uint16 `json:"cols,omitempty"`
	// Terminal-only: seconds to wait after SIGTERM before SIGKILL when reaping
	// the pty's process group. Server-configured (platform settings), so the
	// agent needs no settings of its own.
	GraceSec int `json:"grace_sec,omitempty"`
	// Upgrade: byte length of the binary that follows the header.
	// Storage upload: byte length of the body, -1 when the client sent none.
	Size int64 `json:"size,omitempty"`
	// Storage files (StreamStorageUpload, StreamStorageDownload): the storage
	// and the clean path relative to its root.
	StorageID uint   `json:"storage_id,omitempty"`
	Rel       string `json:"rel,omitempty"`
	// Storage upload: the staging path relative to the storage root
	// (StorageUploadStagingRel), the archive format to unpack the body from
	// into Rel ("" = store the body as the file Rel), and whether an existing
	// Rel may be replaced.
	Staging   string `json:"staging,omitempty"`
	Extract   string `json:"extract,omitempty"`
	Overwrite bool   `json:"overwrite,omitempty"`
	// Storage download: the archive format a directory is packed into.
	Format string `json:"format,omitempty"`
}

// Control-message envelope types (the "t" field).
const (
	THello              = "hello"                // handshake (both directions)
	THeartbeat          = "heartbeat"            // application-level liveness
	TRPCReq             = "rpc.req"              // request/response short actions
	TRPCResp            = "rpc.resp"             //
	TStateSync          = "state.sync"           // full desired-state replay (server→agent)
	TStateUpdate        = "state.update"         // incremental desired-state (server→agent)
	TStatusNode         = "status.node"          // agent→server node status (hardware/health)
	TAgentUpgradeStatus = "agent.upgrade.status" // agent→server asynchronous upgrade result
	TStatusInstance     = "status.instance"      // agent→server instance status
	TStatusBenchmark    = "status.benchmark"     // agent→server benchmark progress
	TRegistered         = "registered"           // server→agent: confirmed node identity
	TReject             = "reject"               // server→agent: handshake rejected before close
	TDataAck            = "data.ack"             // server→agent: data lane accepted, start yamux
)

// Handshake rejection reasons. These are the stable wire values carried in
// Reject.Reason on both the ctrl handshake and the data-lane handshake.
const (
	RejectBadToken      = "bad_token"      // node token missing or unrecognised
	RejectProtoMismatch = "proto_mismatch" // no overlapping protocol version
	RejectStaleSession  = "stale_session"  // data lane SessionID does not match the node's current ctrl session; or a relayed ctrl session another connection replaced
	// RejectGrowthRefused refuses the first connection of a node that has
	// never joined while the server refuses growth (ADR 0131): a node that
	// joins is growth. Reject.Code is the limit's refusal code. Nodes that
	// joined before keep connecting; the agent connects again after its
	// wait and joins once the limit lifts.
	RejectGrowthRefused = "growth_refused"
)

// Envelope is one control-plane message on the ctrl stream.
type Envelope struct {
	T  string          `json:"t"`
	ID uint64          `json:"id,omitempty"`
	D  json.RawMessage `json:"d,omitempty"`
}

// Hello is exchanged first on the ctrl stream in both directions.
type Hello struct {
	ProtoMin int    `json:"proto_min"`
	ProtoMax int    `json:"proto_max"`
	Version  string `json:"version"`
	// Caps are the sender's capabilities: the agent's in its hello, the
	// server's in its reply.
	Caps []string `json:"caps,omitempty"`
	// RuntimeAssetDigests are validated SHA-addressed catalog assets already
	// present in the agent cache. The server omits their content from desired
	// state while retaining the immutable identity and mount contract.
	RuntimeAssetDigests []string `json:"runtime_asset_digests,omitempty"`

	// Agent → server identity. NodeToken is the required identity. The older
	// bootstrap/UUID fields remain as deprecated wire fields for older binaries,
	// but current servers do not authenticate them.
	BootstrapToken string `json:"bootstrap_token,omitempty"`
	NodeUUID       string `json:"node_uuid,omitempty"`
	NodeToken      string `json:"node_token,omitempty"`
	Fingerprint    string `json:"fingerprint,omitempty"`
	Hostname       string `json:"hostname,omitempty"`
	ConnectMode    string `json:"connect_mode,omitempty"` // agent_dial | server_dial
	Smoke          bool   `json:"smoke,omitempty"`        // validate auth/transport without registering a session
	// OwnModelsDir is the directory the agent keeps model files in when that
	// is not the storages' own directory: always for a non-root agent (it
	// cannot create /opt/gpuworks/...), and for a root agent outside the
	// standard /opt/gpuworks layout (a custom --state install must not have
	// its models relocated to the global default). The server records it as
	// the node's own directory for the default local storage when the node
	// has none; a directory an operator set is never replaced.
	OwnModelsDir string `json:"own_models_dir,omitempty"`
	// InstanceID names the agent process that sent the hello: random per
	// process image (an in-place exec starts a new one), the same for every
	// connection the process makes. Two ids taking turns on one node are two
	// agents sharing its token. Agents before it send none.
	InstanceID string `json:"instance_id,omitempty"`
	// HostSystemUUID is the host's firmware system UUID, normalized with
	// NormalizeHostSystemUUID (see host_system_uuid.go for when it is empty).
	HostSystemUUID string `json:"host_system_uuid,omitempty"`
	// ServerURL is the control-plane address this connection dialed,
	// normalized with NormalizeServerURL (see server_url.go).
	ServerURL string `json:"server_url,omitempty"`
	// ManagedDirGroups are the managed directory groups on the node
	// (ManagedDirGroupKey), so the server can name the ones whose deployment
	// is gone in its replay (DesiredState.ReleasedDirGroups).
	ManagedDirGroups []string `json:"managed_dir_groups,omitempty"`
	// ResourceLimitsUnavailable is why the agent does not declare
	// CapLaunchResourceLimits: ErrorResourceLimitsRuntimeUnsupported or
	// ErrorResourceLimitsCgroupUnavailable. Empty when it declares the capability,
	// and from an agent older than it.
	ResourceLimitsUnavailable string `json:"resource_limits_unavailable,omitempty"`
	// AccessAddress carries the agent's current access-address convergence
	// status (unreported revert, probe failure, non-persistable config, etc.).
	AccessAddress *AccessAddressStatus `json:"access_address,omitempty"`
}

// Reject explains why a connection is being closed. It is sent before the
// socket is closed so agents can log an actionable reason instead of only EOF.
type Reject struct {
	Reason string `json:"reason"` // bad_token | proto_mismatch | stale_session | growth_refused
	// Code is the product error code behind the reason, when there is
	// one: for RejectGrowthRefused the code of the limit that refuses
	// growth. An agent logs it; it never acts on its value.
	Code   string `json:"code,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// Registered is the server's reply granting a node identity (bootstrap only).
type Registered struct {
	NodeUUID      string         `json:"node_uuid"`
	NodeToken     string         `json:"node_token"`
	Proto         int            `json:"proto"` // negotiated protocol version
	SessionID     string         `json:"session_id,omitempty"`
	AccessAddress *AccessAddress `json:"access_address,omitempty"`
}

// DataHello is the first line an agent writes on a data-lane WebSocket, before
// layering yamux. The server validates NodeToken with the same per-node token
// check as the ctrl handshake and requires SessionID to equal the node's
// current ctrl SessionID, so a stale data lane can never attach to a newer ctrl
// session. On success the server replies with a TDataAck envelope; on failure
// it replies with a TReject envelope (RejectStaleSession / RejectBadToken).
type DataHello struct {
	NodeToken string `json:"node_token"`
	SessionID string `json:"session_id"`
}

// Heartbeat is the application-level liveness ping (agent→server).
type Heartbeat struct {
	UnixMS int64 `json:"unix_ms"`
}

// GPUInfo is one detected GPU reported in NodeStatus. It carries the facts
// the probe read; the architecture family is not one of them: the server
// derives it from Vendor, ArchID and ComputeCapability
// (accelerator.GPUArch), and ignores the arch_family key older agents send.
type GPUInfo struct {
	// Index is the device index the vendor CLI gives the card, or -1 when
	// the CLI does not list it: a card its driver could not bring up, one
	// passed through to a virtual machine, one with no driver. Such a card
	// has no index to be addressed by, which is why anything lasting (an
	// instance's placement, this card's stored row) keys on PCIeBDF.
	Index             int     `json:"index"`
	UUID              string  `json:"uuid"`
	Name              string  `json:"name"`
	MemoryTotalBytes  int64   `json:"memory_total_bytes"`
	ComputeCapability string  `json:"compute_capability"` // e.g. "8.9"
	Vendor            string  `json:"vendor,omitempty"`   // nvidia | ascend | ppu | amd | hygon | apple
	ArchID            string  `json:"arch_id,omitempty"`  // e.g. sm_90, 910B4, 910C, K100AI, ZW810E, an Apple SoC name
	PCIeBDF           string  `json:"pcie_bdf,omitempty"`
	NUMANode          int     `json:"numa_node"`
	DriverVersion     string  `json:"driver_version,omitempty"`
	PowerLimitWatts   float64 `json:"power_limit_watts,omitempty"`
	MIGEnabled        bool    `json:"mig_enabled,omitempty"` // legacy compatibility
	// Healthy is whether the card is in a state to serve. A current agent
	// fills it from the level and the ownership beside it
	// (accelerator.CardHealthy), so it adds nothing to them; it stays on
	// the wire because an agent predating health levels states only this,
	// and the server turns that into a level when it stores the card.
	Healthy       bool   `json:"healthy"`
	HealthStatus  string `json:"health_status,omitempty"`
	HealthCode    string `json:"health_code,omitempty"`
	HealthMessage string `json:"health_message,omitempty"`
	// ForeignProcesses are compute processes on this card that none of
	// this platform's instances account for: somebody started a workload
	// on the node by hand. The card is not given work while they run,
	// because its memory is already spoken for by something the platform
	// cannot see or plan around.
	ForeignProcesses []CardProcess `json:"foreign_processes,omitempty"`
	// Ownership says whether this node may use the card
	// (accelerator.Card*): empty when it is the node's own, which is also
	// what an agent predating the field reports for every card it lists.
	// A card owned elsewhere is reported so an operator sees the hardware
	// that is physically there, and is never scheduled.
	Ownership string `json:"ownership,omitempty"`
	// Checks are the state of each card check on this card
	// (CapCardChecks). They are reported, never stored with the card: the
	// server keeps them in memory.
	Checks []CardCheck `json:"checks,omitempty"`
}

// CardProcess is a compute process the vendor tool reports on a card.
type CardProcess struct {
	PID int `json:"pid"`
	// Name is the process as the vendor tool names it, which is the
	// executable rather than a command line.
	Name string `json:"name"`
	// MemoryBytes is what it holds on the card, 0 when the tool does not
	// say.
	MemoryBytes int64 `json:"memory_bytes,omitempty"`
}

// AssetReport is an agent-observed filesystem fact. It deliberately contains
// no Ready flag: readiness is derived by the server from the backend's current
// RequiredAssets list, so changing policy does not require an agent upgrade.
type AssetReport struct {
	Backend string   `json:"backend"`
	Root    string   `json:"root"`
	Files   []string `json:"files"`
}

const (
	PartitionProbePassed  = "passed"
	PartitionProbeFailed  = "failed"
	PartitionProbeSkipped = "skipped"
)

// PartitionProbeResult is the result of running the real partition injection
// path inside a short-lived container. Unlike AssetReport, this is behavioral
// evidence: a backend is ready only after a passed result has been reported.
type PartitionProbeResult struct {
	Backend   string    `json:"backend"`
	GPUIndex  *int      `json:"gpu_index,omitempty"` // nil is a legacy backend-wide result; 0 is a valid GPU index
	Status    string    `json:"status"`              // passed | failed | skipped
	Detail    string    `json:"detail,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

// Peer-memory states (SysInfo.PeerMemory).
const (
	PeerMemoryLoaded  = "loaded"
	PeerMemoryMissing = "missing"
)

// SysInfo is the host summary reported in NodeStatus.
type SysInfo struct {
	Hostname         string `json:"hostname"`
	OS               string `json:"os"`
	Kernel           string `json:"kernel"`
	Arch             string `json:"arch"`
	CPUModel         string `json:"cpu_model"`
	CPUCores         int    `json:"cpu_cores"`
	MemTotalKB       int64  `json:"mem_total_kb"`
	MemAvailKB       int64  `json:"mem_avail_kb"`
	DiskTotalKB      int64  `json:"disk_total_kb"`
	DiskAvailKB      int64  `json:"disk_avail_kb"`
	GPUVendor        string `json:"gpu_vendor,omitempty"`
	GPUDriver        string `json:"gpu_driver,omitempty"`
	NvidiaDriver     string `json:"nvidia_driver,omitempty"`
	Framework        string `json:"framework,omitempty"` // cuda | cann | hggc | rocm | dtk | metal
	FrameworkVersion string `json:"framework_version,omitempty"`
	ModelsRoot       string `json:"models_root,omitempty"`
	RuntimeDriver    string `json:"runtime_driver,omitempty"`
	RuntimePlugin    string `json:"runtime_plugin,omitempty"`
	// RuntimeGPUBlocked is the code for why this node's container runtime
	// cannot run instances, or is empty when it can: the selected runtime
	// cannot give a container the node's accelerators
	// (accelerator.RuntimeGPUBlocked*), or the runtime the agent was told
	// to use never came up and RuntimeDriver is empty
	// (RuntimeUnavailable*, ADR 0097). The agent decides it, because only
	// the agent can see whether the vendor's container plugin is installed
	// or its runtime answers; the server cannot tell from RuntimePlugin,
	// which is a display string, nor from an empty RuntimeDriver, which an
	// older agent also sends while it starts. A code rather than a
	// sentence, so the operator reads it in their own language.
	RuntimeGPUBlocked string `json:"runtime_gpu_blocked,omitempty"`
	// PeerMemory is whether the host's RDMA NICs can register this node's
	// cards' memory: PeerMemoryLoaded or PeerMemoryMissing for the vendor's
	// peer-memory module, empty when the host has no RDMA NIC or the vendor
	// has no such module (and from an agent that predates the field). PD
	// modes that move the KV over RDMA run only where it is loaded.
	PeerMemory string `json:"peer_memory,omitempty"`
	// KubeUnschedulable is a Kubernetes node's own cordon (spec.unschedulable),
	// as its agent reads it; always false on other nodes.
	KubeUnschedulable bool `json:"kube_unschedulable,omitempty"`
	// SlurmNode is the node's Slurm name while the agent borrows its cards
	// from Slurm (ADR 0075). SlurmUnavailable is the code (SlurmNode*) for
	// why Slurm will not start jobs there, empty when it will. SlurmReason
	// is Slurm's own text for it, for the operator only; never parsed.
	SlurmNode        string `json:"slurm_node,omitempty"`
	SlurmUnavailable string `json:"slurm_unavailable,omitempty"`
	SlurmReason      string `json:"slurm_reason,omitempty"`
	// RuntimeFallbackFrom is the runtime auto-detection passed over, and
	// RuntimeFallbackReason the code saying why: it cannot give a container
	// this node's accelerators (accelerator.RuntimeGPUBlocked*), its daemon
	// is installed but did not answer at startup
	// (RuntimeFallbackDaemonNotReady), its daemon refuses the agent's
	// account the socket (RuntimeFallbackSocketPermissionDenied), or
	// accelerator.RuntimeGPUReady once it
	// can serve and the agent has yet to switch back. Both empty when nothing
	// was passed over.
	RuntimeFallbackFrom   string `json:"runtime_fallback_from,omitempty"`
	RuntimeFallbackReason string `json:"runtime_fallback_reason,omitempty"`
	// RuntimeFallbackSocket is what the agent found about the daemon socket
	// its account may not open, sent only with
	// RuntimeFallbackSocketPermissionDenied.
	RuntimeFallbackSocket *RuntimeSocketDenial `json:"runtime_fallback_socket,omitempty"`
	Runtimes              []string             `json:"runtimes,omitempty"`
	// AcceleratorVendors is every vendor whose cards are in the host, the
	// one the node manages (GPUVendor) included, so the operator can choose
	// another (AcceleratorPreference). Empty when the host's PCI bus cannot
	// be read, as in a container.
	AcceleratorVendors []AcceleratorPresence `json:"accelerator_vendors,omitempty"`
	// Keep this field on the wire even when it is an empty, non-nil slice.
	// That lets the server distinguish a current agent that observed no files
	// ([]) from an older agent that did not know the field at all (null after
	// decoding). This is the same compatibility pattern used by image_refs.
	PartitionAssets []AssetReport `json:"partition_assets"`
	// Keep this field on the wire even when empty. nil after decoding therefore
	// identifies an older agent that predates behavioral partition probes.
	PartitionProbes []PartitionProbeResult `json:"partition_probes"`
	// PartitionSafetyProtocol is the level of the partition safety contract
	// this agent keeps (PartitionSafety*); zero for an agent that keeps none.
	// Each level includes the ones below it, and the server reads it from
	// every report, so rolling an agent back revokes what it no longer keeps
	// for new placements (not for what was placed under the higher level).
	PartitionSafetyProtocol int `json:"partition_safety_protocol,omitempty"`
}

// Path usage kinds that measure a storage: its directory or mount point on the
// node, and an nfs_cache storage's node cache.
const (
	PathKindStorage      = "storage"
	PathKindStorageCache = "storage_cache"
)

// PathUsage reports statfs for a managed path without recursively scanning it.
type PathUsage struct {
	Kind string `json:"kind"` // models | udocker | docker | storage | storage_cache | managed_dirs
	// StorageID names the storage a storage or storage_cache entry measures.
	StorageID      uint   `json:"storage_id,omitempty"`
	Path           string `json:"path"`
	TotalBytes     int64  `json:"total_bytes"`
	AvailableBytes int64  `json:"available_bytes"`
	// SharesDiskWith names the other kinds in the same report that measure
	// this same filesystem. Only the managed_dirs entry states it: admission
	// charges a launch's image and weights against the managed directories'
	// free space only when they land on the same disk.
	SharesDiskWith []string `json:"shares_disk_with,omitempty"`
}

// NodeStatus is the periodic node-level report (status.node).
type NodeStatus struct {
	Sys           SysInfo         `json:"sys"`
	GPUs          []GPUInfo       `json:"gpus"`
	GPUProbeOK    *bool           `json:"gpu_probe_ok,omitempty"`
	GPUProbeError string          `json:"gpu_probe_error,omitempty"`
	TopoRaw       string          `json:"topo_raw,omitempty"` // vendor topology CLI output
	Images        []ImagePresence `json:"images,omitempty"`
	PathUsage     []PathUsage     `json:"path_usage,omitempty"`
	// Network is nil from agents that predate network inventory reporting, so
	// the server keeps the previous inventory instead of clearing it.
	Network *NetInventory `json:"network,omitempty"`
	// RuntimeProxy is the proxy the container runtime itself pulls through,
	// for a runtime whose pulls run in a daemon (dockerd). Nil when the
	// runtime pulls in the agent's own process, or from an older agent.
	RuntimeProxy *RuntimeProxyStatus `json:"runtime_proxy,omitempty"`
	// NVIDIAIsolation is set while this Kubernetes node's NVIDIA instance
	// pods are kept to their own card by CUDA_VISIBLE_DEVICES alone, and
	// absent while they are kept to it strictly (or the node has no NVIDIA
	// card, or does not run on Kubernetes). Every report states it afresh,
	// so absent also clears an earlier one.
	NVIDIAIsolation *NVIDIAIsolation `json:"nvidia_isolation,omitempty"`
	// UCXNetlinkHang is set while the host's kernel hangs UCX (NIXL), absent
	// otherwise; every report states it afresh, so absent clears it.
	UCXNetlinkHang *UCXNetlinkHang `json:"ucx_netlink_hang,omitempty"`

	// GPUProbeTimedOut distinguishes a timed-out inventory from other failed probes.
	GPUProbeTimedOut bool `json:"gpu_probe_timed_out,omitempty"`
}

// PeerRelayReady is consumed by the coordinator before forwarding TLS bytes.
type PeerRelayReady struct {
	Error string `json:"error,omitempty"`
}

// PeerRelayWaitClosedParams waits for a target data stream's attachment release.
type PeerRelayWaitClosedParams struct {
	Kind       string `json:"kind"`
	TransferID string `json:"transfer_id"`
}
