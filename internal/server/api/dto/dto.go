// Package dto holds the API-facing shapes. Entities never cross the api
// boundary; store rows are mapped to these explicitly.
package dto

import (
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// GPUHealthField is one value the agent read from the vendor tool when it
// judged the card, named as the tool names it. A field with no name is a
// sentence from an agent that predates structured evidence.
type GPUHealthField struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// GPUHealthGuide holds the vendor commands for a card's health finding: Probe
// reproduces the evidence fields, Recheck is the vendor tool's readable view
// of the same state, Actions are the recovery commands the tool itself names.
type GPUHealthGuide struct {
	Probe   string   `json:"probe"`
	Recheck string   `json:"recheck,omitempty"`
	Actions []string `json:"actions,omitempty"`
}

// GPU is the API view of a store.GPU.
type GPU struct {
	Index                 int                         `json:"index"`
	UUID                  string                      `json:"uuid"`
	Name                  string                      `json:"name"`
	ComputeCapability     string                      `json:"compute_capability"`
	ArchFamily            string                      `json:"arch_family"`
	Vendor                string                      `json:"vendor,omitempty"`
	ArchID                string                      `json:"arch_id,omitempty"`
	MemoryTotalBytes      int64                       `json:"memory_total_bytes"`
	MemoryCapacityKnown   bool                        `json:"memory_capacity_known"`
	PowerLimitWatts       float64                     `json:"power_limit_watts,omitempty"`
	PCIeBDF               string                      `json:"pcie_bdf,omitempty"`
	NUMANode              int                         `json:"numa_node"`
	PartitionCapabilities []proto.PartitionCapability `json:"partition_capabilities,omitempty"`
	MIGEnabled            bool                        `json:"mig_enabled,omitempty"`
	// Ownership is empty for a card this node may use, otherwise why not
	// (accelerator.Card*): it is reported so an operator sees the hardware
	// that is physically there.
	Ownership string `json:"ownership,omitempty"`
	// Schedulable is whether work may be placed on this card, as the
	// server decided it. A client reads it rather than deriving its own
	// rule from the fields that explain why.
	Schedulable bool `json:"schedulable"`
	// ForeignProcesses are compute processes on this card that none of the
	// platform's instances account for, so it is not offered for work
	// while they run.
	ForeignProcesses []proto.CardProcess `json:"foreign_processes,omitempty"`
	// SchedulingStopped: an operator took the card out of scheduling; only
	// they put it back. SchedulingAllowed: an operator enabled scheduling;
	// it persists until disabled, regardless of time or reports.
	// SchedulingActions are what an operator may do
	// to it now (stopped, schedulable), decided by the server.
	SchedulingStopped bool     `json:"scheduling_stopped,omitempty"`
	SchedulingAllowed bool     `json:"scheduling_allowed,omitempty"`
	SchedulingActions []string `json:"scheduling_actions,omitempty"`
	// SchedulingHeldBy names the extension source that holds the card out
	// of scheduling (a card holder); absent when none does. SchedulingHold
	// says why, as a product message a client renders in its language,
	// with Message as the English fallback. While it is held the card is
	// not Schedulable and SchedulingActions never offers schedulable.
	SchedulingHeldBy string           `json:"scheduling_held_by,omitempty"`
	SchedulingHold   *ProductMessage  `json:"scheduling_hold,omitempty"`
	HealthStatus     string           `json:"health_status,omitempty"`
	HealthCode       string           `json:"health_code,omitempty"`
	HealthMessage    string           `json:"health_message,omitempty"`
	HealthEvidence   []GPUHealthField `json:"health_evidence,omitempty"`
	HealthGuide      *GPUHealthGuide  `json:"health_guide,omitempty"`
}

// Node is the API view of a store.Node.
type Node struct {
	UUID string `json:"uuid"`
	// Scheduling is schedulable, cordoned or draining.
	Scheduling string `json:"scheduling"`
	// SchedulingBy is who set Scheduling: operator or platform; absent on a
	// schedulable node, or a cordon set before the author was recorded. The
	// platform lifts only its own.
	SchedulingBy string `json:"scheduling_by,omitempty"`
	// CordonReason is why the platform holds the node out of scheduling
	// now (runtime_gpu_blocked, card_needs_host_reboot, kube_unschedulable,
	// slurm_node_unavailable); absent unless SchedulingBy is platform. A client renders the code in its language.
	CordonReason string `json:"cordon_reason,omitempty"`
	// CordonMessage is why an extension holds the node out of scheduling
	// (a scheduling holder, whose source SchedulingBy names once a report
	// applied it); absent when none does. A client renders the code in its
	// language, with Message as the English fallback.
	CordonMessage *ProductMessage `json:"cordon_message,omitempty"`
	// Uncordon is what turning scheduling back on does, decided by the
	// server: allowed; confirm, when the platform has a reason to cordon the
	// node and will do so again on its next report; refused, while an
	// extension holds the node (CordonMessage says why).
	Uncordon string `json:"uncordon"`
	Name     string `json:"name,omitempty"`
	Token    string `json:"token,omitempty"`
	// InstallCommand installs this node's agent, and is also how a node
	// whose agent the platform cannot restore itself is brought back. It
	// carries the token, so it is returned only alongside it.
	InstallCommand string  `json:"install_command,omitempty"`
	State          string  `json:"state"`
	Hostname       string  `json:"hostname"`
	OS             string  `json:"os"`
	Kernel         string  `json:"kernel"`
	Arch           string  `json:"arch"`
	CPUModel       string  `json:"cpu_model"`
	CPUCores       int     `json:"cpu_cores"`
	MemTotalGiB    float64 `json:"mem_total_gib"`
	DiskTotalGiB   float64 `json:"disk_total_gib"`
	GPUCount       int     `json:"gpu_count"`
	HasGPU         *bool   `json:"has_gpu"`
	// GPUProbeError is why the last accelerator probe failed and
	// GPUProbeFailedAt since when probes have been failing, so a reader
	// knows the cards shown are as the last successful probe left them and
	// for how long. Absent once a probe succeeds.
	GPUProbeError     string     `json:"gpu_probe_error,omitempty"`
	GPUProbeFailedAt  *time.Time `json:"gpu_probe_failed_at,omitempty"`
	GPUVendor         string     `json:"gpu_vendor,omitempty"`
	GPUDriver         string     `json:"gpu_driver,omitempty"`
	NvidiaDriver      string     `json:"nvidia_driver,omitempty"`
	Framework         string     `json:"framework,omitempty"`
	FrameworkVersion  string     `json:"framework_version,omitempty"`
	PathUsage         any        `json:"path_usage,omitempty"`
	RuntimeDriver     string     `json:"runtime_driver,omitempty"`
	RuntimePreference string     `json:"runtime_preference,omitempty"`
	// RuntimeChoices are the runtime preferences the operator may set on
	// this node (PATCH /nodes/{uuid}/runtime), in the order to offer them;
	// absent when the node has no choice to make (a Kubernetes node runs
	// its instances as pods of its cluster). A Mac offers only auto.
	RuntimeChoices []string `json:"runtime_choices,omitempty"`
	// RuntimePlugin is the installed vendor container plugin, for display
	// ("NVIDIA Container Toolkit 1.17.4"); absent when none is installed.
	RuntimePlugin string `json:"runtime_plugin,omitempty"`
	// RuntimeGPUPlugin names the vendor container plugin this node's
	// accelerators need under its runtime (accelerator.RuntimeGPUPlugin);
	// absent when they need none. It is what gpu_plugin_missing is missing.
	RuntimeGPUPlugin string `json:"runtime_gpu_plugin,omitempty"`
	// RuntimeGPUBlocked is the code for why this node's container runtime
	// cannot run instances: the vendor plugin is not installed
	// (gpu_plugin_missing), the daemon that has it was never configured to
	// use it (gpu_runtime_unconfigured), or the runtime the agent was told
	// to use never came up: it does not answer (runtime_unreachable) or
	// could not be set up (runtime_setup_failed). While it is set the
	// platform keeps the node cordoned, and turning scheduling back on is
	// shown as going against it. A client renders the code in its own
	// language, naming the plugin from RuntimeGPUPlugin.
	RuntimeGPUBlocked string `json:"runtime_gpu_blocked,omitempty"`
	// SlurmNode is the node's name in Slurm, present while its agent borrows
	// the node's cards from Slurm. SlurmUnavailable is the code for why Slurm
	// will not start jobs on it (gres_missing, invalid_registration, down,
	// drained), absent when it will; SlurmReason is Slurm's own Reason text
	// for display as written. SlurmFixes are the steps that bring the node
	// back, in order, built by the server for the code; a client shows the
	// text for each step's Code in its own language and the commands as
	// they are.
	SlurmNode        string         `json:"slurm_node,omitempty"`
	SlurmUnavailable string         `json:"slurm_unavailable,omitempty"`
	SlurmReason      string         `json:"slurm_reason,omitempty"`
	SlurmFixes       []NodeSlurmFix `json:"slurm_fixes,omitempty"`
	// RuntimeFallbackFrom is the runtime the agent passed over (docker |
	// nerdctl), and RuntimeFallbackReason why: gpu_plugin_missing or
	// gpu_runtime_unconfigured when it cannot give a container this node's
	// cards, daemon_not_ready when its daemon did not answer while the agent
	// started, or gpu_ready once it can serve and the agent switches back when
	// the node is idle, socket_permission_denied when the agent's account may
	// not open its daemon socket (RuntimeFallbackSocket says more).
	// RuntimeFallbackPlugin names the plugin that runtime needs
	// (accelerator.RuntimeGPUPlugin). All empty when nothing was passed over.
	RuntimeFallbackFrom   string `json:"runtime_fallback_from,omitempty"`
	RuntimeFallbackReason string `json:"runtime_fallback_reason,omitempty"`
	RuntimeFallbackPlugin string `json:"runtime_fallback_plugin,omitempty"`
	// RuntimeFallbackSocket is present only with socket_permission_denied.
	RuntimeFallbackSocket *RuntimeSocketDenial `json:"runtime_fallback_socket,omitempty"`
	// AcceleratorPreference is the operator's choice of which vendor's
	// cards the node manages: auto, a vendor, or absent when never chosen
	// (which is automatic). AcceleratorVendors is every vendor whose cards
	// the agent last saw on the host's bus, the managed one (GPUVendor)
	// included, and on a Kubernetes node only the vendors that run there;
	// a client offers the choice only when it lists more than one.
	AcceleratorPreference string                      `json:"accelerator_preference,omitempty"`
	AcceleratorVendors    []proto.AcceleratorPresence `json:"accelerator_vendors,omitempty"`
	Runtimes              []string                    `json:"runtimes,omitempty"`
	PartitionCapabilities []proto.PartitionCapability `json:"partition_capabilities,omitempty"`
	Labels                map[string]string           `json:"labels"`
	// SystemLabels are the labels the platform generates from the node's own
	// facts (planning.SystemLabels). They are kept apart from Labels, which
	// an operator writes, because only one of the two can be edited.
	SystemLabels []SystemLabel `json:"system_labels,omitempty"`
	// Source is the external platform the node joined through; absent for a
	// node added by hand.
	Source *NodeSource `json:"source,omitempty"`
	// SourceUnknown: where the node came from could not be read, so Source
	// is absent without the node having been added by hand.
	SourceUnknown bool `json:"source_unknown,omitempty"`
	// ManagementAddress is the address the node's agent reaches the server
	// from: its address on the management network.
	ManagementAddress string `json:"management_address,omitempty"`
	// ComputeNetwork / ComputeAddress name the network the node would use
	// for compute traffic on its own (its compute network, else the
	// management network) and its address there.
	ComputeNetwork string `json:"compute_network,omitempty"`
	ComputeAddress string `json:"compute_address,omitempty"`
	ServerURL      string `json:"server_url,omitempty"`
	// ServerURLEditable says an administrator can change ServerURL (PUT
	// /nodes/{uuid}/server-url): the node was enrolled with one for an
	// agent that dials the server.
	ServerURLEditable bool `json:"server_url_editable,omitempty"`
	// AgentServerURL is the server address the node's agent reports dialing
	// right now, given in the node detail only when it differs from ServerURL
	// so an administrator can adopt it. It is never adopted on its own.
	AgentServerURL    string `json:"agent_server_url,omitempty"`
	ConnectMode       string `json:"connect_mode,omitempty"`
	ServerDialAddress string `json:"server_dial_address,omitempty"`
	// ServerDialAddressEditable says the operator can change
	// ServerDialAddress (PUT /nodes/{uuid}/server-dial-address): the server
	// dials this node.
	ServerDialAddressEditable bool          `json:"server_dial_address_editable,omitempty"`
	ServerDialListen          string        `json:"server_dial_listen,omitempty"`
	AgentVersionChange        string        `json:"agent_version_change,omitempty"`
	AgentEligibility          string        `json:"agent_eligibility,omitempty"`
	AccessAddressState        string        `json:"access_address_state,omitempty"`
	AgentVersion              string        `json:"agent_version,omitempty"`
	Caps                      []string      `json:"caps,omitempty"`
	LastRemoteAddr            string        `json:"last_remote_addr,omitempty"`
	LastRejectReason          string        `json:"last_reject_reason,omitempty"`
	LastRejectAt              *time.Time    `json:"last_reject_at,omitempty"`
	LastSeenAt                *time.Time    `json:"last_seen_at,omitempty"`
	RecoveryPhase             string        `json:"recovery_phase,omitempty"`
	RecoveryAttempts          int           `json:"recovery_attempts,omitempty"`
	LastProbeAt               *time.Time    `json:"last_probe_at,omitempty"`
	LastRecoveryError         string        `json:"last_recovery_error,omitempty"`
	LastRecoveryCode          string        `json:"last_recovery_code,omitempty"` // names LastRecoveryError; absent on errors recorded before codes
	HasSSHCredential          bool          `json:"has_ssh_credential"`
	CreatedAt                 time.Time     `json:"created_at"`
	GPUs                      []GPU         `json:"gpus"`
	Topology                  *NodeTopology `json:"topology,omitempty"`
	// GPUIsolation is set while the node's NVIDIA instance pods are kept to
	// their own card by CUDA alone (soft isolation); absent when strict, and
	// while the node is offline.
	GPUIsolation *NodeGPUIsolation `json:"gpu_isolation,omitempty"`
	// UCXNetlinkHang is set while the node's kernel hangs UCX (NIXL), so PD
	// over NIXL cannot start on it; absent otherwise, and while the node is
	// offline.
	UCXNetlinkHang *NodeUCXNetlinkHang `json:"ucx_netlink_hang,omitempty"`
	// ContainerResourceLimits says whether the node's agent can enforce
	// container CPU and memory limits (ADR 0121 decision 7), from its live
	// session; set on the node detail only.
	ContainerResourceLimits *NodeContainerResourceLimits `json:"container_resource_limits,omitempty"`
	// SleepOrderGen says whether the node's agent echoes sleep/wake command
	// generation numbers (proto.CapSleepOrderGen), from its live session; set
	// on the node detail only.
	SleepOrderGen *NodeSleepOrderGen `json:"sleep_order_gen,omitempty"`
}

// NodeContainerResourceLimits is whether a node can enforce container
// limits. Status is supported, unsupported or unknown (the node is offline);
// Code says why an unsupported node cannot: a RESOURCE_LIMITS_* code the
// agent reported, or AGENT_UPGRADE_REQUIRED for an agent that predates
// saying so. Params are the code's parameters: a RESOURCE_LIMITS_* code
// names the node's runtime, as the launch refusal of the same code does.
type NodeContainerResourceLimits struct {
	Status string                             `json:"status"`
	Code   string                             `json:"code,omitempty"`
	Params *NodeContainerResourceLimitsParams `json:"params,omitempty"`
}

// NodeContainerResourceLimitsParams are the parameters of a node's
// container limit code.
type NodeContainerResourceLimitsParams struct {
	Runtime string `json:"runtime"`
}

// SystemLabel is one generated node label: a key in the reserved
// gpuworks.ai namespace, one of the node's values for it, and how to show
// that value. A key appears once per value a node carries.
//
// Display is the text to show when nothing translates the value - a node or
// network name, a GPU model, a CPU architecture. DisplayCode names an
// existing client translation for the values that are platform vocabulary
// (a vendor, the management network) and is absent for the rest.
type SystemLabel struct {
	Key         string `json:"key"`
	Value       string `json:"value"`
	Display     string `json:"display"`
	DisplayCode string `json:"display_code,omitempty"`
}

// Liveness is the part of the /healthz payload a live server process gives
// from its build alone. It is the whole answer of a control-plane member
// whose business is closed, which has no business service to count with.
// Edition is the build's edition (version.Edition), shown for support; it
// never changes what the server does.
type Liveness struct {
	Status  string `json:"status"`
	Version string `json:"version"`
	Edition string `json:"edition"`
}

// Health is the /healthz payload of a server whose business is open: its
// liveness and what the business service counts.
type Health struct {
	Liveness
	Nodes    int `json:"nodes"`
	Sessions int `json:"sessions"`
}

// MemberAnswers is what a control-plane cluster member says of itself: live,
// business-ready, the scheduling leader, a candidate for the cluster entry,
// once it refused business the refusals per code since it started, and when
// the member certificate it presents runs out.
type MemberAnswers struct {
	Live             bool              `json:"live"`
	BusinessReady    bool              `json:"business_ready"`
	Schedulable      bool              `json:"schedulable"`
	EntryCandidate   bool              `json:"entry_candidate"`
	BusinessRefusals map[string]uint64 `json:"business_refusals,omitempty"`
	// CertificateExpiresAt is the end of the first member certificate this
	// member presents: its own, or its database process's when that one still
	// presents an earlier certificate (docs/adr/0119). A member renews a third
	// of a lifetime before it, so a value less than that away means renewal
	// is failing. Absent on a member without a certificate.
	CertificateExpiresAt *time.Time `json:"certificate_expires_at,omitempty"`
	// ClockOffset is how far this member's clock is from the leader's, as
	// measured on its route to the leader (docs/adr/0109, decision 12).
	// Absent on the leader, which is the reference, until 3 of the member's
	// last 5 probes measured it, and once 3 probes in a row have taken no
	// new median.
	ClockOffset *MemberClockOffset `json:"clock_offset,omitempty"`
	// StorageStalls is this member's storage stall warning while it stands
	// (docs/adr/0125-storage-stalls-against-the-election-timeout.md). It is a
	// notice only: it changes none of the answers above.
	StorageStalls *MemberStorageStalls `json:"storage_stalls,omitempty"`
	// MaterialDigests is this member's trust-root digest warning while it
	// stands (docs/adr/0109-member-serving-state.md, decision 10, amendment
	// of 2026-12-12): its disk does not keep up with re-reading those
	// files. Under CLUSTER_MATERIAL_DIGESTS_STALE the member's proofs have
	// no answer.
	MaterialDigests *MemberMaterialDigests `json:"material_digests,omitempty"`
	// MaterialReplicas reports canonical replica integrity findings on this
	// member: active corruption of this source member's own canonical replica
	// and the latest atomic repair of a corrupted canonical replica since
	// process start. Absent when neither has occurred.
	MaterialReplicas *MemberMaterialReplicas `json:"material_replicas,omitempty"`
	// ProofRenewals reports candidate material-proof renewals that exceeded
	// this member's storage-tier slow-renewal budget S since process start,
	// with the latest slow renewal's stage breakdown (ADR 0109 decision 10).
	// Absent when no renewal has exceeded S.
	ProofRenewals *MemberProofRenewals `json:"proof_renewals,omitempty"`
	// Materials is this member's visible data-tier material gaps (count and
	// oldest missing duration per class) and trust-root files that kept
	// changing for three consecutive passes (ADR 0148 decisions 3 and 6).
	// It is informational only and does not affect business readiness.
	Materials *MemberMaterials `json:"materials,omitempty"`
	// CatalogReplay reports why the leader has not yet replayed this build's
	// embedded image and inference template catalogs (ADR 0151 decisions 1-2).
	// Absent when the catalogs already match this build, once replay finishes,
	// or on a member that does not lead.
	CatalogReplay *MemberCatalogReplay `json:"catalog_replay,omitempty"`
}

// MemberCatalogReplay reports that the leader is waiting for every confirmed
// cluster member to answer with its build before replaying embedded catalogs
// (ADR 0151 decisions 1-2).
type MemberCatalogReplay struct {
	State             string    `json:"state"`
	Reason            string    `json:"reason"`
	Build             string    `json:"build"`
	SeededBuild       string    `json:"seeded_build,omitempty"`
	TotalMembers      int       `json:"total_members"`
	MatchingMembers   int       `json:"matching_members"`
	MismatchedMembers []string  `json:"mismatched_members,omitempty"`
	UnansweredMembers []string  `json:"unanswered_members,omitempty"`
	Since             time.Time `json:"since"`
}

// MemberMaterials is one control-plane member's visible material gaps and
// unstable files (ADR 0148 decisions 3 and 6).
type MemberMaterials struct {
	Missing  map[string]MemberMaterialMissing `json:"missing,omitempty"`
	Unstable map[string]int                   `json:"material_unstable,omitempty"`
}

// MemberMaterialMissing summarizes one material class's missing wanted files
// on a control-plane member.
type MemberMaterialMissing struct {
	Count         int   `json:"count"`
	OldestSeconds int64 `json:"oldest_seconds"`
}

// MemberMaterialDigests is a trust-root digest warning: the code
// (CLUSTER_MATERIAL_DIGESTS_BEHIND past warn_ms, 2.5 proof windows;
// CLUSTER_MATERIAL_DIGESTS_STALE past limit_ms, 3 windows) and its
// parameters: the oldest digest's age oldest_age_ms, the files counted
// (entries) and their bytes, the re-reads' latest rate read_bytes_per_s
// (0 before one), and since, when the warning began.
type MemberMaterialDigests struct {
	Code          string    `json:"code"`
	OldestAgeMS   int64     `json:"oldest_age_ms"`
	WarnMS        int64     `json:"warn_ms"`
	LimitMS       int64     `json:"limit_ms"`
	Entries       int       `json:"entries"`
	Bytes         int64     `json:"bytes"`
	ReadBytesPerS int64     `json:"read_bytes_per_s"`
	Since         time.Time `json:"since"`
}

// MemberStorageStalls is a storage stall warning: the code (one of
// CLUSTER_STALLS_EXCEED_TIER, CLUSTER_STALLS_TIER_RECORDED and
// CLUSTER_STALLS_TOO_LONG_FOR_ANY_TIER) and its parameters, durations in
// milliseconds. In over_minutes of the last window_minutes minutes this
// member's own log writes (log_write_max_ms, the longest) or its database's
// main loop (loop_late_max_ms, the latest) stalled past threshold_ms, its
// election_timeout_ms ÷ 1.25, under the storage tier it runs (tier) and
// records (recorded_tier, absent when it cannot be read). suggested_tier is
// the tier that covers the stalls and steps the tiers to roll through to it,
// both only for the first code; limit_ms is the longest stall any tier
// covers, only for the third. since is when the warning began.
type MemberStorageStalls struct {
	Code              string    `json:"code"`
	Tier              string    `json:"tier"`
	RecordedTier      string    `json:"recorded_tier,omitempty"`
	ElectionTimeoutMS int64     `json:"election_timeout_ms"`
	ThresholdMS       int64     `json:"threshold_ms"`
	LogWriteMaxMS     int64     `json:"log_write_max_ms"`
	LoopLateMaxMS     int64     `json:"loop_late_max_ms"`
	OverMinutes       int       `json:"over_minutes"`
	WindowMinutes     int       `json:"window_minutes"`
	SuggestedTier     string    `json:"suggested_tier,omitempty"`
	Steps             []string  `json:"steps,omitempty"`
	LimitMS           int64     `json:"limit_ms,omitempty"`
	Since             time.Time `json:"since"`
}

// MemberClockOffset is a member's clock minus the leader's, in milliseconds
// (positive when the member is fast), true to within uncertainty_ms; the
// leader measured against; the state ok, warn (beyond 5 s) or closed (beyond
// 30 s, and until back within 5 s: readiness and business answer 503
// CLUSTER_CLOCK_SKEW); and when that median was taken, which is not the
// time of the last sample: a probe without a sample still retakes the median
// from older samples left in the window, so measured_at can be newer than
// every sample behind it, by up to about 5 probe periods.
type MemberClockOffset struct {
	OffsetMS      int64     `json:"offset_ms"`
	UncertaintyMS int64     `json:"uncertainty_ms"`
	Leader        uint64    `json:"leader"`
	State         string    `json:"state"`
	MeasuredAt    time.Time `json:"measured_at"`
}

// MemberHealth is the authenticated /api/v1/healthz payload of a
// control-plane cluster member: the server's health and the member's
// answers. The counts are absent when they could not be read, as in the
// public liveness answer.
type MemberHealth struct {
	Liveness
	Nodes    *int `json:"nodes,omitempty"`
	Sessions *int `json:"sessions,omitempty"`
	MemberAnswers
}

// CardSchedulingRequest sets whether one card of a node takes new work: the
// card is named by its PCI address (pcie_bdf), or by its UUID when it has
// none; scheduling is stopped or schedulable.
type CardSchedulingRequest struct {
	PCIeBDF    string `json:"pcie_bdf,omitempty"`
	UUID       string `json:"uuid,omitempty"`
	Scheduling string `json:"scheduling"`
}

// NodeSchedulingRequest sets whether a node takes new replicas
// (PUT /nodes/{uuid}/scheduling): schedulable, cordoned (nothing new is
// launched there) or draining (cordoned, and the replicas a pool placed
// there are replaced on other nodes before they are retired).
type NodeSchedulingRequest struct {
	Scheduling string `json:"scheduling"`
}

// NodeReplicas is what still runs on a node, for following a drain
// (GET /nodes/{uuid}/replicas).
type NodeReplicas struct {
	DrainOffline bool          `json:"drain_offline,omitempty"`
	Scheduling   string        `json:"scheduling"`
	Items        []NodeReplica `json:"items"`
}

// NodeReplica is one instance on a node and whether a drain moves it: "pool"
// replicas are replaced on another node; a "pinned" deployment names only
// this node, so its replica waits until the node is schedulable or the
// deployment's node requirements change; a "named" one is a multi-node or PD
// rank that names its node: a drain starts its unit on other nodes first and
// moves it once that runs, or it waits when no node fits.
type NodeReplica struct {
	Instance     string `json:"instance"`
	DeploymentID uint   `json:"deployment_id"`
	Deployment   string `json:"deployment"`
	State        string `json:"state"`
	Kind         string `json:"kind"`
	// Latest scheduler feedback and failed attempt are observations, not a
	// separate persisted drain state. Only populated while awaiting replacement.
	DrainReason   *ScheduleReason `json:"drain_reason,omitempty"`
	DrainReasonAt *time.Time      `json:"drain_reason_at,omitempty"`
	DrainMessage  string          `json:"drain_message,omitempty"`
	// DrainFailure is the failed attempt's structured reason; absent for an
	// attempt without one, whose DrainMessage is all there is.
	DrainFailure *ProductMessage `json:"drain_failure,omitempty"`
}

// NodeEviction is what POST /nodes/{uuid}/evict took off the node: the
// leaders it set draining, the replicas they fill rebuilt wherever they may
// run.
type NodeEviction struct {
	Evicted []string `json:"evicted"`
}

// NodeSource is the external platform a node joined through
// (store.NodeSource): an instance of a platform account an agent was
// installed on, or a Kubernetes cluster whose DaemonSet runs the agent.
type NodeSource struct {
	// Resource is what the node is on the platform (a provider.Resource):
	// vm | container | host for an instance, kubernetes for a cluster node;
	// empty when the platform's kind does not say.
	Resource string `json:"resource"`
	// ProviderID, ProviderName and ProviderKind name the account; absent for
	// a cluster connected on its own.
	ProviderID   uint   `json:"provider_id,omitempty"`
	ProviderName string `json:"provider_name,omitempty"`
	ProviderKind string `json:"provider_kind,omitempty"`
	// ClusterUUID and ClusterName name the cluster entry of a cluster node.
	ClusterUUID string `json:"cluster_uuid,omitempty"`
	ClusterName string `json:"cluster_name,omitempty"`
}

// RuntimeSocketDenial is a container daemon socket the node agent's account
// may not open, as the agent found it, and the operator's way out.
type RuntimeSocketDenial struct {
	// Cause is the server's reading of the facts (RuntimeSocketCause*); a
	// client words its notice by it.
	Cause string `json:"cause"`
	// Socket is the socket's path; Group the group that owns it, absent when
	// its gid has no name on the host, and GID that group's id, absent when
	// the agent could not read the socket.
	Socket string `json:"socket"`
	Group  string `json:"group,omitempty"`
	GID    *int   `json:"gid,omitempty"`
	// Account is the account the agent runs as, absent when it could not
	// tell.
	Account string `json:"account,omitempty"`
	// SameNameGID is the id of another group of the socket group's name that
	// the account is in, as a directory service (NIS, LDAP) may define;
	// absent when there is none. Being in it does not open the socket.
	SameNameGID int `json:"same_name_gid,omitempty"`
	// Supervisor is what restarts the agent: systemd, nohup (the install's
	// agent-restart.sh), or absent when the agent cannot tell.
	Supervisor string `json:"supervisor,omitempty"`
	// Command adds the account to the group (unless that is done) and
	// restarts the agent the way it was installed; without a known
	// supervisor it only adds the account. Absent when the cause is not
	// group membership, or the account or the group's name is unknown.
	Command string `json:"command,omitempty"`
}

// Why the agent's account may not open the socket (RuntimeSocketDenial.Cause).
const (
	// RuntimeSocketCauseNotInGroup: the account is not in the socket's
	// group; adding it and restarting the agent lets it in.
	RuntimeSocketCauseNotInGroup = "not_in_group"
	// RuntimeSocketCauseRestartPending: the account database already lists
	// the account in the group; only a restart of the agent is missing.
	RuntimeSocketCauseRestartPending = "restart_pending"
	// RuntimeSocketCauseGroupHeld: the agent already holds the group, so the
	// socket's mode or a security module (SELinux, AppArmor) refuses it.
	RuntimeSocketCauseGroupHeld = "group_held"
	// RuntimeSocketCauseRootGroup: the socket belongs to the root group,
	// which a service account should not join.
	RuntimeSocketCauseRootGroup = "root_group"
	// RuntimeSocketCauseUnknown: the agent could not read the socket's group.
	RuntimeSocketCauseUnknown = "unknown"
)

// NodeSlurmFix is one step that brings a Slurm node back to running jobs.
type NodeSlurmFix struct {
	// Code names the step: gres_conf (add the line to gres.conf on the Slurm
	// manager node), reconfigure, resume, restart_slurmd (on the node),
	// resume_drained (once the drain's cause is dealt with), check_slurmd (on
	// the node).
	Code string `json:"code"`
	// Commands are run in order, as written, where the step's text says.
	Commands []string `json:"commands"`
}
