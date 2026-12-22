// Package planning ties the estimator and scheduler to stored state so both the
// deploy-form evaluation and the controller's scheduling use identical logic:
// build the model estimate + node snapshot, run the scheduler, and (for the
// chosen tp) produce the VRAM breakdown.
package planning

import (
	"context"
	"fmt"
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/estimate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
	pkgest "gpuworks.ai/gpuworks/pkg/estimate"
	"gpuworks.ai/gpuworks/pkg/modelconfig"
)

// Input is one placement evaluation.
type Input struct {
	Model *store.Model
	// WeightModel and WeightRanks describe rank-scoped weights (ADR 0076):
	// the artifact this rank's primary mount reads in place of Model's, and
	// how many ranks share the model; zero for weights the same on every rank.
	WeightModel *store.Model
	WeightRanks int
	// SpecWeightBytes is the authoritative catalog estimate when a legacy model
	// row has not yet been hydrated with metadata.
	SpecWeightBytes int64
	// RuntimeWeightBytes is the selected loader layout's resident weight size.
	// It may be smaller than the repository/download size when a repository
	// contains mutually exclusive layouts (for example Mistral consolidated and
	// Hugging Face indexed shards).
	RuntimeWeightBytes int64
	// ComponentWeightBytes is the non-primary component weights the whole
	// group holds, a rank-scoped component's counted once per rank; what one
	// node stores of them is ComponentArtifacts'.
	ComponentWeightBytes int64
	// KVBytesPerToken is the model's measured KV cost per token across the
	// tensor-parallel group. Zero means unmeasured, and the breakdown then
	// reports no token capacity rather than a derived one.
	KVBytesPerToken int64
	// ComponentArtifacts lets disk admission account for each component's
	// node-local present/partial/absent state. When omitted, the aggregate
	// component bytes are reserved conservatively.
	ComponentArtifacts []Artifact
	// RuntimeImageBytes is the catalog's unpacked image size estimate. It is
	// checked against the runtime filesystem independently from model storage.
	RuntimeImageBytes int64
	// RuntimeImageCached is an agent-observed cache fact. true means the
	// runtime image is already present and requires no additional disk; false
	// and nil conservatively reserve the catalog estimate.
	RuntimeImageCached *bool
	// ManagedDirBytes is what the template's writable directories declare
	// (deploy.ManagedDirBytes); admission reserves it, with the KV disk
	// tier's ceiling, on the disk the node keeps managed directories on
	// (deploy.ManagedDiskBytes, managedDirAdmission).
	ManagedDirBytes int64
	Node            *store.Node // must be loaded with GPUs
	Engine          string
	Quick           deploy.LaunchConfig
	// Parallel is the deployment's parallelism; an unstated one lets the
	// scheduler choose the GPU count on a single node.
	Parallel parallelism.Spec
	// ExpertParallel is set when the launch spreads the routed experts over
	// every data-parallel replica (deploy.ExpertParallelAcrossReplicas): a
	// replica's cards then hold only its share of the experts.
	ExpertParallel bool
	// EngramInHostMemory is set when the launch arguments state that the
	// Engram tables stay in host memory (deploy.EngramTablesStatedInHostMemory),
	// and EngramPlacementUnstated when they do not mention Engram at all.
	EngramInHostMemory      bool
	EngramPlacementUnstated bool
	// CPUOffloadBudgetReplaced is set when other arguments decide what
	// cpu_offload_gb would (deploy.ReplacesCPUOffloadBudget).
	CPUOffloadBudgetReplaced bool
	GPUIndexes               []int // optional manual GPU selection
	// Consent is what the request says about the cards beyond GPUIndexes:
	// the operator chose them (Placement.OperatorPinned), which consents to
	// sharing them with processes outside the platform. It is set in one
	// place per path (launchInput; the deploy form's evaluation goes
	// through it too); the platform's own pins leave it zero.
	Consent        scheduler.Consent
	VRAMLimitBytes int64 // > 0 = dGPU memory-limited (shareable) deployment
	// CustomCommand means the engine command can set a memory budget or load
	// weights differently from the managed launch configuration.
	CustomCommand bool
	// Sleepable is the deployment's declaration that it may be put to sleep,
	// a platform feature not every vendor provides.
	Sleepable         bool
	PD                bool
	PartitionBackend  string
	PlacementResolver string
	RequestedFeatures *proto.RequestedFeatures
	// KVDiskMinKernel is the lowest kernel the launch's KV disk tier runs on,
	// as its image declares it (ADR 0098); empty without a disk tier or a
	// declared floor.
	KVDiskMinKernel string
	TargetRequests  map[int]TargetCardRequest
	ValidateGPU     func(store.GPU) error
	// ServingUnavailable rejects the node: its management network may not
	// serve and it has no serving network of its own. PlanLaunch sets it from
	// its Networks.
	ServingUnavailable bool
	// Unloaded plans against the node as if nothing ran on it: every card
	// free and present, no disk spoken for. What is left is what the node
	// is - its cards, their memory, the dtypes they run, whether it may serve
	// - so a refusal here is one no amount of waiting fixes (CanEverFit).
	Unloaded bool
	// ExcludeDeploymentID previews the node without that deployment's
	// instances: an edit of the deployment replaces them, so what they hold
	// now is not in the way of the launch being previewed. Zero excludes none.
	ExcludeDeploymentID uint
	// ExcludeInstanceUUID previews the node without that one instance: a
	// replacement checked before the instance it replaces goes (a rolling
	// restart) is not charged what that instance holds. Empty excludes none.
	ExcludeInstanceUUID string
	// DeploymentID is the launching deployment's, zero for one not created
	// yet: its own instances never give up their cards to it (launchYield).
	DeploymentID uint
	// YieldPolicy is the launching deployment's (yieldpolicy.Never, Idle, ...):
	// a sleeping deployment that does not share its cards with that policy
	// keeps its whole claim on them (yieldpolicy.SharesCardsWith), so the
	// launch does not take cards it would want back. Empty reads as never.
	YieldPolicy string
	// ExplainHolders names, when the launch does not fit only because yield
	// policy keeps it off awake holders' cards, those holders (launchHeld).
	// The deploy form's evaluation asks for it; the controller does not.
	ExplainHolders bool
	// Tenant is the tenant the launch is for, whose holders and sleepers a
	// refusal names: the launching deployment's, or the caller's for one not
	// created yet. Cards are shared by every tenant, so a holder of another tenant is
	// counted, never named (ADR 0099 decision 7). Zero reads as the default
	// tenant.
	Tenant store.TenantID
	// ModelRules are the deployment's model source rules (store.SourceRules).
	ModelRules store.SourceRules
}

// UnsupportedFeatureReasons reports why no accelerator card can satisfy these
// requested capabilities, using the same per-card gate as placement.
func UnsupportedFeatureReasons(node *store.Node, features ...accelerator.Feature) []scheduler.Reason {
	return TargetRefusals(node, features, nil)
}

// Artifact identifies one independently downloaded model tree.
type Artifact struct {
	ModelID      uint
	StorageBytes int64
}

// Output bundles the schedule result and the VRAM breakdown.
// ScheduleResult and ScheduleReason re-export the scheduler's answer shapes:
// callers that read a plan's result (the API's automatic placement among them)
// stay decoupled from the scheduler package itself.
type ScheduleResult = scheduler.Result
type ScheduleReason = scheduler.Reason

type Output struct {
	GPUCandidates []scheduler.GPUCandidate

	Result    scheduler.Result
	Breakdown estimate.Breakdown
	// CPUOffload is what Breakdown and Result deducted for weights kept in
	// host memory.
	CPUOffload estimate.CPUOffload
	Config     *modelconfig.Config
	Warnings   []messages.Warning
	Eviction   []EvictSuggestion // when no fit but sleeping these would free room
	// Yield is set when no fit but the deployments sharing the node's cards
	// by yield policy would make room by giving them up (launchYield).
	Yield *LaunchYield
	// Reserved is set when no fit only because sleepers keep their cards for
	// a request's wake against this launch (launchReserved).
	Reserved *LaunchReserved
	// Held is set when no fit only because yield policy keeps the launch off
	// awake holders' cards, and only when Input.ExplainHolders asks (launchHeld).
	Held           *LaunchHeld
	Placement      placement.Result
	PlacementError error
}

// startupGiB keeps small, positive engine budgets distinguishable from zero.
func startupGiB(bytes int64) string {
	gib := float64(bytes) / (1 << 30)
	if gib > 0 && gib < 0.1 {
		return fmt.Sprintf("%.2g", gib)
	}
	return fmt.Sprintf("%.1f", gib)
}

// ManualStartupWarning identifies the admission decision carried to the
// create response and the instance timeline.
func (o *Output) ManualStartupWarning() *messages.Warning {
	for i := range o.Warnings {
		if o.Warnings[i].Code == messages.WarningPlanningManualGPUStartup {
			return &o.Warnings[i]
		}
	}
	return nil
}

// Preserve each rank's warning when evaluation and creation deduplicate them.
func (o *Output) identifyStartupRank(req *LaunchRequest) {
	if req.PD == nil && req.Topology.NNodes <= 1 {
		return
	}
	warning := o.ManualStartupWarning()
	if warning == nil {
		return
	}
	warning.Params["rank"] = req.Topology.NodeRank
	warning.Params["node"] = req.Node.DisplayName()
	if req.PD != nil {
		warning.Params["role"] = req.PD.Role
	}
}

// engineReserveBase is what the engine itself holds back besides weights and
// KV. It is declared by the engine's own profile rather than by the estimator,
// because only the adapter knows which engine it is; an engine that declares
// none leaves it zero and the estimator's measured default model applies.
func engineReserveBase(engine string) int64 {
	profile, err := deploy.ProfileForEngine(engine)
	if err != nil {
		return 0
	}
	return profile.ReserveBase
}

// Evaluate estimates and schedules a deployment onto a node.
func (in Input) Evaluate(st EvaluateReader) Output {
	var out Output
	cfg := LoadConfig(in.Model)
	out.Config = cfg
	if _, err := deploy.ProfileForEngine(in.Engine); err != nil {
		out.Warnings = append(out.Warnings, messages.NewWarning(messages.WarningPlanningEngineUnavailable, map[string]any{"engine": in.Engine, "detail": err.Error()}))
	}

	// Native fitting is an intent, never a negative token-count estimate.
	maxLen := max(in.Quick.MaxModelLen, 0)
	if maxLen <= 0 && cfg != nil {
		// Unset and native auto-fit contexts use the model limit as an estimate
		// ceiling, not a prediction of the engine's eventual fitted length.
		maxLen = cfg.MaxPositionEmbeddings
	}
	kvDtype := in.Quick.KVCacheDtype
	storageWeightBytes := in.Model.WeightBytes
	if storageWeightBytes <= 0 && in.SpecWeightBytes > 0 {
		storageWeightBytes = in.SpecWeightBytes
	}
	weightBytes := storageWeightBytes
	if in.RuntimeWeightBytes > 0 {
		weightBytes = in.RuntimeWeightBytes
	}
	weightBytes *= int64(max(in.WeightRanks, 1)) // one rank's share stated; the group holds every rank's
	// residentWeightBytes is what the cards of one data-parallel replica hold,
	// the figure the scheduler and the breakdown divide over its
	// tensor-parallel group. With the experts spread over every replica that
	// is the non-expert part whole and only the replica's share of the
	// experts; disk and the KV disk tier still count the whole checkpoint.
	// Engram tables in host memory are on no card, so they are not spread
	// either; the estimate deducts them whole.
	cpuOffload := wholeCardCPUOffload(in, cfg, weightBytes)
	residentWeightBytes := weightBytes
	if in.ExpertParallel {
		residentWeightBytes = estimate.ExpertParallelReplicaWeightBytes(weightBytes-cpuOffload.HostTableBytes, in.Parallel.Normalized().DP) + cpuOffload.HostTableBytes
	}
	componentWeightBytes := in.ComponentWeightBytes
	if componentWeightBytes < 0 {
		componentWeightBytes = 0
	}
	totalWeightBytes := weightBytes + componentWeightBytes
	runtimeImageBytes := in.RuntimeImageBytes
	if in.RuntimeImageCached != nil && *in.RuntimeImageCached {
		runtimeImageBytes = 0
	}
	storageAdmit := admitStorage(st, in, storageWeightBytes, componentWeightBytes)
	diskNeedBytes := storageAdmit.NeedBytes
	managedDirs := managedDirAdmission(st, in.Node, deploy.ManagedDiskBytes(in.ManagedDirBytes, in.Quick, weightBytes), diskNeedBytes, runtimeImageBytes)
	// KV cache is allocated dynamically by the serving engine. It is exposed as
	// an informational capacity estimate below, but is intentionally excluded
	// from scheduler startup admission.
	mmEncoder := pkgest.MMEncoderRuntimeBytes(cfg, in.Quick.Dtype)

	// dtype support check (drives a hard filter + a warning).
	vendor, archID, arch, cc := nodeGPUProfile(in.Node)
	dtypeOK, dtypeReason := estimate.DtypeSupportForGPU(vendor, archID, arch, in.Quick.Dtype, in.Quick.Quantization, cc)
	for _, q := range estimate.ArchQuirks(arch) {
		out.Warnings = append(out.Warnings, messages.NewWarning(messages.WarningPlanningGPUArchCaution, map[string]any{"detail": q}))
	}

	view := ledgerView{excludeDeployment: in.ExcludeDeploymentID, excludeInstance: in.ExcludeInstanceUUID, reserved: reservedAgainst(st, in.YieldPolicy), servingUnavailable: in.ServingUnavailable}
	snap := nodeSnapshot(st, in.Node, dtypeOK, dtypeReason, view)
	snap.ManagedDirDiskAvailBytes = managedDirs.AvailBytes
	if in.Unloaded {
		// A card that is busy or unhealthy now is a reason to wait, not to
		// refuse; so is a disk that is full now.
		for i := range snap.GPUs {
			snap.GPUs[i].AllocatedBytes, snap.GPUs[i].SleepingBytes = 0, 0
			snap.GPUs[i].WholeGPUAllocated, snap.GPUs[i].ForeignBytes = false, 0
			snap.GPUs[i].BlockedByForeignUse = false
			// A node whose runtime does not carry the card is not a
			// reason to wait: the card stays refused.
			if snap.GPUs[i].RuntimeRefusal == nil {
				snap.GPUs[i].Schedulable = true
			}
		}
		diskNeedBytes, runtimeImageBytes = 0, 0
		managedDirs = managedDirNeed{}
		// A storage that is not ready here, or a cache full of models in use,
		// passes with time; a model larger than the cache cap does not.
		if storageAdmit.Refusal != nil && storageAdmit.Refusal.Code != scheduler.ReasonModelExceedsCacheLimit {
			storageAdmit.Refusal = nil
		}
	} else if storageAdmit.AvailBytes > 0 {
		snap.DiskAvailBytes = storageAdmit.AvailBytes
	}
	candidates := snap
	candidates.GPUs = append([]scheduler.GPU(nil), snap.GPUs...)
	// Inventory-only cards also need feedback, but never enter the scheduler's pool.
	for _, gpu := range in.Node.GPUs {
		if !accelerator.CardUsable(gpu.Ownership) {
			candidates.GPUs = append(candidates.GPUs, scheduler.GPU{Index: gpu.Index})
		}
	}
	// Target preflight constrains the plan, while candidates deliberately keep
	// the full card list so a user can see alternatives to an explicit choice.
	// Runtime refusals remain visible there through GPU.RuntimeRefusal and the
	// scheduler's per-card refusal reason.
	if NeedsTargetPreflight(in.Node) {
		if refusal := constrainTargetGPUs(in, &snap); refusal != nil {
			out.Result = scheduler.Result{OK: false, Message: *refusal, Explain: scheduler.Explain{Filters: []scheduler.Reason{*refusal}}}
			return out
		}
	}
	// This is the one place an unset utilization becomes a number. A deployment
	// that stated none runs at the engine's own default and carries no
	// --gpu-memory-utilization flag, so the estimate has to size against that
	// same default - which the dictionary records, and which nothing else in
	// the estimator, the reserve or the scheduler is allowed to guess at.
	util := in.Quick.GPUMemUtil
	if util <= 0 {
		util = deploy.DefaultGPUMemUtil(in.Engine)
	}
	// One reserve for this deployment, computed once and handed to both the
	// scheduler and the breakdown: the number a user is shown and the number
	// admission enforces have to be the same one.
	reserveBase := engineReserveBase(in.Engine)
	graphs := in.Quick.EnforceEager == nil || !*in.Quick.EnforceEager
	residentBytes := residentWeightBytes + componentWeightBytes
	dgpuStartupBudget, dgpuStartupOffload, reserve := dgpuStartupBudgetFor(in, residentBytes, util, reserveBase, arch, graphs)
	maxUtil := deploy.MaxGPUMemUtil(in.Engine)
	req := scheduler.Request{
		MaxGPUMemUtil:           maxUtil,
		ReserveAtMax:            estimate.ReserveBytes(reserveBase, arch, graphs, maxUtil),
		ReserveBytes:            reserve,
		ReserveBase:             reserveBase,
		WeightBytes:             residentBytes,
		MMEncoderBytes:          mmEncoder,
		CPUOffload:              cpuOffload,
		DiskNeedBytes:           diskNeedBytes,
		RuntimeDiskNeedBytes:    runtimeImageBytes,
		ManagedDirNeedBytes:     managedDirs.NeedBytes,
		HeadCount:               estimate.HeadCount(cfg),
		AllowedGPUIndexes:       in.GPUIndexes,
		Consent:                 in.Consent,
		PerGPULimitBytes:        in.VRAMLimitBytes,
		DGPUStartupBudgetBytes:  dgpuStartupBudget,
		DGPUStartupOffloadBytes: dgpuStartupOffload,
		PartitionBackend:        in.PartitionBackend,
		GPUMemUtil:              util,
		StorageRefusal:          storageAdmit.Refusal,
		KVDiskMinKernel:         in.KVDiskMinKernel,
		Features:                requestedInputFeaturesForVendor(in, snap.Vendor),
		UtilizationIsShare:      deploy.UtilizationSizesMemory(in.Engine),
		ContractUsesFullCard:    !deploy.UtilizationSizesMemory(in.Engine),
	}
	req.Parallel = in.Parallel
	if !in.Parallel.Stated() && strings.TrimSpace(in.PlacementResolver) != "" && len(in.GPUIndexes) > 0 {
		// A user-selected list is exact for a topology resolver. Treating it as
		// a pool would evaluate only a subset and silently turn an explicit
		// eight-card request into a one-card candidate.
		req.AllowedTPs = []int{len(in.GPUIndexes)}
	}
	var candidateError error
	if strings.TrimSpace(in.PlacementResolver) != "" {
		req.EvaluateCandidate = func(candidate []scheduler.GPU) scheduler.CandidateEvaluation {
			indexes := make([]int, len(candidate))
			for index := range candidate {
				indexes[index] = candidate[index].Index
			}
			resolved, err := placement.Resolve(context.Background(), in.PlacementResolver, placementGPU(in.Node, indexes, len(in.GPUIndexes) == 0, in.Parallel.NNodes))
			if err != nil {
				candidateError = err
				return scheduler.CandidateEvaluation{RejectionReason: err.Error()}
			}
			if resolved.Reason != "" {
				return scheduler.CandidateEvaluation{RejectionReason: resolved.Reason}
			}
			return scheduler.CandidateEvaluation{GPUMemoryBytesPerDevice: resolved.GPUMemoryMiBPerDevice << 20, Preference: resolved.Prefer}
		}
	}
	out.GPUCandidates = scheduler.GPUCandidates(req, candidates)
	out.Result = scheduler.Schedule(req, snap)
	out.Warnings = append(out.Warnings, crossCPUWarnings(snap.Topology, in.Parallel, out.Result)...)
	explainDiskRefusal(st, in, req, snap, &out.Result)
	explainManagedDirRefusal(in, managedDirs, &out.Result)
	if candidateError != nil && !out.Result.OK {
		out.PlacementError = candidateError
	}
	if out.Result.OK && out.Result.Plan != nil && strings.TrimSpace(in.PlacementResolver) != "" {
		out.Placement, out.PlacementError = placement.Resolve(context.Background(), in.PlacementResolver, placementGPU(in.Node, out.Result.Plan.GPUIndexes, len(in.GPUIndexes) == 0, in.Parallel.NNodes))
		if out.PlacementError == nil && out.Placement.Reason != "" {
			out.PlacementError = fmt.Errorf("placement rejected chosen GPU set: %s", out.Placement.Reason)
		}
	}

	// The breakdown is per GPU within one DP replica, using the same
	// completed TP × PP topology as scheduling and launch assembly.
	count, indexes := out.Result.SizingGroup()
	parallel := in.Parallel
	if count > 0 {
		parallel = parallel.Assigned(count)
	}
	tp := max(1, parallel.World())
	runtimeMemoryBytesPerGPU := int64(0)
	if out.Placement.GPUMemoryMiBPerDevice > 0 {
		runtimeMemoryBytesPerGPU = out.Placement.GPUMemoryMiBPerDevice << 20
	} else if !out.Result.OK {
		if len(indexes) == 0 {
			indexes = in.GPUIndexes
		}
		runtimeMemoryBytesPerGPU = refusedPlacementContract(in.PlacementResolver, in.Node, indexes, len(in.GPUIndexes) == 0, in.Parallel.NNodes)
	}
	out.CPUOffload = cpuOffload
	out.Breakdown = estimate.Compute(estimate.Params{
		Config: cfg, ReserveBase: reserveBase, WeightBytes: residentWeightBytes, ComponentWeightBytes: componentWeightBytes, PerDtype: nil,
		KVDtype: kvDtype, Dtype: in.Quick.Dtype, KVBytesPerToken: in.KVBytesPerToken,
		ReserveBytes: reserve,
		MaxModelLen:  maxLen, TP: tp, CPUOffload: cpuOffload, CPUOffloadTP: parallel.TP,
		GPUMemUtil: breakdownGPUMemUtil(util, runtimeMemoryBytesPerGPU, req.ContractUsesFullCard), VRAMLimitBytes: in.VRAMLimitBytes,
		GPUCapacityBytes:         selectedGPUCapacity(in.Node, indexes),
		RuntimeMemoryBytesPerGPU: runtimeMemoryBytesPerGPU,
	})
	if plan := out.Result.Plan; plan != nil && plan.EstimateOverBudget {
		out.Warnings = append(out.Warnings, messages.NewWarning(messages.WarningPlanningManualGPUStartup, map[string]any{
			"required_gib":  startupGiB(plan.PerGPUBytes),
			"available_gib": startupGiB(plan.EstimateBudgetBytes),
		}))
	}
	if totalWeightBytes == 0 {
		out.Warnings = append(out.Warnings, messages.NewWarning(messages.WarningPlanningModelWeightUnknown, nil))
	}
	// No fit → suggest sleeping sleepable instances to free room (confirm-based;
	// the platform never sleeps silently).
	if !out.Result.OK {
		out.Eviction = suggestEviction(st, in.Node, req, view, in.Tenant)
		// Only a launch that shares cards by yield policy may wait for
		// holders, and only one sleepers keep cards from may be refused by
		// their name, or one whose evaluation asks who holds its cards
		// (ExplainHolders): anything else reads nothing more. One read of
		// the node's instances serves every re-plan.
		shares := in.YieldPolicy != "" && in.YieldPolicy != yieldpolicy.Never
		if !in.Unloaded && !isNilReader(st) && (shares || view.reserved != nil || in.ExplainHolders) {
			if insts, err := st.InstancesForNode(in.Node.ID); err == nil {
				out.Yield = launchYield(st, in.Node, insts, in.DeploymentID, in.YieldPolicy, req, dtypeOK, dtypeReason, view)
				if out.Yield != nil {
					out.Yield.Tenant = in.Tenant
				} else {
					out.Reserved = launchReserved(st, in.Node, insts, req, dtypeOK, dtypeReason, view)
					if out.Reserved != nil {
						out.Reserved.Tenant = in.Tenant
					}
				}
				if out.Yield == nil && out.Reserved == nil && in.ExplainHolders {
					out.Held = launchHeld(st, in.Node, insts, in.DeploymentID, in.YieldPolicy, req, dtypeOK, dtypeReason, view)
					if out.Held != nil {
						out.Held.Tenant = in.Tenant
					}
				}
			}
		}
		if !in.Unloaded {
			explainForeignRelease(in.Node, req, snap, &out)
		}
	}
	if out.Result.OK && !(in.Engine == deploy.EngineVLLM && in.Quick.MaxModelLen == -1) && out.Breakdown.ContextExceedsKVPool() {
		// Deliberately non-blocking (GWKS-79): new attention layouts and engine
		// versions can make the KV estimate wrong. Keep Fits, OK and the plan
		// from startup/resource admission so evaluate, create and controller
		// retries all allow the same operator-selected configuration. Do not
		// turn this warning back into a rejection or silently clamp max_model_len;
		// only the actual engine launch can settle the KV capacity question.
		b := out.Breakdown
		out.Warnings = append(out.Warnings, messages.NewWarning(messages.WarningPlanningKVBelowContext, map[string]any{
			"kv_tokens": b.EstimatedKVTokens, "max_model_len": b.MaxModelLen,
		}))
	}
	return out
}
