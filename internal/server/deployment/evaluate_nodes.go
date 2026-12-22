package deployment

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/partitioncap"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Eligibility reason codes. They ride the ScheduleReason vocabulary so the
// client translates them the way it translates every other schedule reason;
// they describe the draft's own constraints, so they belong to the deploy form
// rather than the scheduler.
const (
	ReasonNodeOffline         = "node_offline"
	ReasonNodeCordoned        = "node_cordoned"
	ReasonRequirementsUnmet   = "node_requirements_unmet"
	ReasonRequirementsInvalid = "node_requirements_invalid"
	ReasonVendorMismatch      = "vendor_mismatch"
	ReasonChipMismatch        = "chip_mismatch"
)

// evaluateEligibleNodes runs every node through the predicate chain the draft
// itself states - online state, whether it takes new replicas, the node requirements (vendor included) and
// the template's GPU predicate - and reports each node eligible or not with
// its reasons. It is O(nodes) over the same facts evaluate already resolves
// and deliberately does no scheduling: scoring is the candidates list's job,
// not this one. Requirements that could not be read (reqsErr) make every
// node ineligible: the dropdown must not offer nodes the draft may exclude.
//
// For an automatic draft (automatic) it also answers which dGPU backend the
// eligible pool offers: the first eligible node's ready one
// (partitioncap.Preferred), nil when none has one. Such a draft has no node to
// read that from until a placement fits, and a placement that only fits as a
// dGPU slice never fits before the quota is set, so the form gates its quota
// on this instead. A draft that names its node reads the node's own, so the
// per-node derivation is skipped for it.
//
// The third result is the nodes the answer was read from, with their cards,
// in the order of the first.
//
// floor is the driver floor of the draft's image (planning.LoadImageDriverFloor):
// a node otherwise eligible whose NVIDIA driver is below it is not, with the
// reason scheduler.ReasonImageDriverTooOld - always for the platform's own
// image, and for a user's image only while another node meets it (ADR 0019,
// 2026-12-02 amendment).
func (s *Service) evaluateEligibleNodes(selection templateSelection, reqs map[string][]string, reqsErr error, automatic bool, loadTargetRequests func(*store.Node) map[int]planning.TargetCardRequest, floor *deploy.DriverFloor) ([]dto.EligibleNode, *proto.PartitionCapability, []*store.Node) {
	nodes, err := s.d.Store.ListNodes()
	if err != nil || len(nodes) == 0 {
		return nil, nil, nil
	}
	var predicate *chipmatch.Predicate
	var unsupported []chipmatch.Unsupported
	if selection.Model != nil {
		unsupported, _ = decodeUnsupported(*selection.Model)
	}
	if selection.Spec != nil {
		decoded, err := DecodeSpecPredicate(*selection.Spec)
		if err != nil {
			predicate = nil
		} else {
			predicate = &decoded
		}
	}
	// matchesTemplate is the draft's own GPU rule: an unnamed-spec preview
	// matches any candidate spec, since no leader has chosen one yet; a settled
	// draft matches its single predicate.
	matchesTemplate := func(gpu store.GPU) bool {
		if selection.CandidateSpecs != nil {
			reported := chipmatch.ReportedGPU(gpu.Name, gpu.Vendor, gpu.ArchID, gpu.ComputeCapability)
			return chipmatch.Select(reported, selection.CandidateSpecs, unsupported).Matched
		}
		return predicate == nil || gpuMatchesChipPredicate(gpu, *predicate, unsupported)
	}
	var candidateNames []string
	for _, candidate := range selection.CandidateSpecs {
		candidateNames = append(candidateNames, candidate.Name)
	}
	slices.Sort(candidateNames)
	candidateNames = slices.Compact(candidateNames)
	all := make([]*store.Node, 0, len(nodes))
	for index := range nodes {
		all = append(all, &nodes[index])
	}
	resolved := s.resolveForRequirements(all, reqs)
	// The default target vendor is a hardware constraint, not evidence that a
	// user's label selection worked. Match the remaining conditions independently
	// so a vendor failure cannot mask a later label mismatch.
	explicit := make(map[string][]string, len(reqs))
	for key, values := range reqs {
		if !planning.IsVendorRequirement(&planning.UnmetRequirement{Key: key}) {
			explicit[key] = values
		}
	}
	out := make([]dto.EligibleNode, 0, len(nodes))
	var poolPartition *proto.PartitionCapability
	var belowFloor []belowAdvisoryFloor
	for _, node := range all {
		name := node.Name
		if name == "" {
			name = node.Hostname
		}
		entry := dto.EligibleNode{UUID: node.UUID, Name: name, Eligible: true}
		if reqsErr == nil && len(explicit) > 0 {
			matches := planning.MatchRequirements(node, resolved, explicit) == nil
			entry.RequirementsMatch = &matches
		}
		reason := func(code string, params map[string]any) {
			entry.Eligible = false
			entry.Reasons = append(entry.Reasons, dto.ScheduleReason{Code: code, Params: params})
		}
		if node.State != store.NodeStateOnline {
			reason(ReasonNodeOffline, nil)
		}
		if !node.Scheduling.TakesReplicas() {
			reason(ReasonNodeCordoned, map[string]any{"node": node.DisplayName()})
		}
		if reqsErr != nil {
			reason(ReasonRequirementsInvalid, map[string]any{"detail": reqsErr.Error()})
		} else if err := planning.MatchRequirements(node, resolved, reqs); err != nil {
			var unmet *planning.UnmetRequirement
			switch {
			case errors.As(err, &unmet) && planning.IsVendorRequirement(unmet):
				reason(ReasonVendorMismatch, map[string]any{"vendor": planning.RequirementVendor(reqs), "actual_gpus": reportedGPUFacts(node)})
			default:
				reason(ReasonRequirementsUnmet, map[string]any{"detail": err.Error()})
			}
		}
		switch {
		case selection.CandidateSpecs != nil && !slices.ContainsFunc(node.OwnedGPUs(), matchesTemplate):
			reason(ReasonChipMismatch, map[string]any{"candidate_specs": candidateNames, "actual_gpus": reportedGPUFacts(node)})
		case predicate != nil && !nodeMatchesChipPredicate(node, *predicate, unsupported):
			var required struct {
				ArchID string `json:"arch_id"`
			}
			_ = json.Unmarshal([]byte(selection.Spec.GPUs), &required)
			params := map[string]any{"predicate": strings.TrimSpace(selection.Spec.GPUs), "required_vendor": predicate.Vendor, "required_cc": predicate.CC, "required_name": predicate.Name, "actual_gpus": reportedGPUFacts(node)}
			if archID := strings.TrimSpace(required.ArchID); archID != "" {
				params["required_arch_id"] = archID
			}
			reason(ReasonChipMismatch, params)
		}
		// Only a node that passed the ordinary eligibility filters needs the
		// resolved launch capability preflight. Mixed nodes are checked by physical
		// card below; offline, cordoned, mismatched and template-ineligible nodes
		// do not trigger request parsing.
		if entry.Eligible && selection.CandidateSpecs != nil {
			// Hardware matching is known now. Command-dependent checks wait
			// until a leader determines which spec provides the launch.
			for _, refusal := range planning.TargetRefusals(node, []accelerator.Feature{accelerator.FeatureMultiNode}, matchesTemplate) {
				reason(refusal.Code, refusal.Params)
			}
		} else if entry.Eligible && planning.NeedsTargetPreflight(node) {
			requests := map[int]planning.TargetCardRequest{}
			if loadTargetRequests != nil {
				requests = loadTargetRequests(node)
			}
			for _, refusal := range planning.TargetRefusalsByCard(node, matchesTemplate, func(gpu store.GPU) planning.TargetCardRequest { return requests[gpu.Index] }) {
				reason(refusal.Code, refusal.Params)
			}
		}
		if entry.Eligible {
			if refusal := planning.DriverFloorRefusal(floor, node); refusal != nil {
				if floor.Hard {
					reason(refusal.Code, refusal.Params)
				} else {
					belowFloor = append(belowFloor, belowAdvisoryFloor{index: len(out), refusal: refusal})
				}
			}
		}
		if automatic && entry.Eligible && poolPartition == nil {
			if capability, ok := partitioncap.Preferred(planning.PartitionNode(node)); ok {
				poolPartition = &capability
			}
		}
		out = append(out, entry)
	}
	// A user's image keeps the nodes below its floor while no other node is
	// eligible; otherwise they are left out like the platform's image's.
	if len(belowFloor) > 0 && eligibleCount(out) > len(belowFloor) {
		for _, below := range belowFloor {
			out[below.index].Eligible = false
			out[below.index].Reasons = append(out[below.index].Reasons, dto.ScheduleReason{Code: below.refusal.Code, Params: below.refusal.Params})
		}
	}
	for i := range out {
		out[i].Selectable = out[i].Eligible
	}
	return out, poolPartition, all
}

// belowAdvisoryFloor is an eligible node below a user image's driver floor.
type belowAdvisoryFloor struct {
	index   int
	refusal *scheduler.Reason
}

func eligibleCount(nodes []dto.EligibleNode) int {
	n := 0
	for _, node := range nodes {
		if node.Eligible {
			n++
		}
	}
	return n
}

// nodeMatchesChipPredicate answers whether any reported GPU satisfies the
// template's GPU predicate under the model's unsupported rules.
func nodeMatchesChipPredicate(node *store.Node, predicate chipmatch.Predicate, unsupported []chipmatch.Unsupported) bool {
	for _, gpu := range node.OwnedGPUs() {
		if gpuMatchesChipPredicate(gpu, predicate, unsupported) {
			return true
		}
	}
	return false
}

// Report facts, not a second predicate implementation. Empty CC stays unknown;
// mixed cards retain their own capabilities instead of inventing a node-wide CC.
func reportedGPUFacts(node *store.Node) []map[string]string {
	out := make([]map[string]string, 0, len(node.OwnedGPUs()))
	for _, gpu := range node.OwnedGPUs() {
		reported := chipmatch.ReportedGPU(gpu.Name, gpu.Vendor, gpu.ArchID, gpu.ComputeCapability)
		facts := map[string]string{"name": reported.Name, "vendor": reported.Vendor, "cc": strings.TrimSpace(gpu.ComputeCapability)}
		if archID := strings.TrimSpace(gpu.ArchID); archID != "" {
			facts["arch_id"] = archID
		}
		out = append(out, facts)
	}
	return out
}

func gpuMatchesChipPredicate(gpu store.GPU, predicate chipmatch.Predicate, unsupported []chipmatch.Unsupported) bool {
	reported := chipmatch.ReportedGPU(gpu.Name, gpu.Vendor, gpu.ArchID, gpu.ComputeCapability)
	return chipmatch.Select(reported, []chipmatch.Spec{{GPUs: predicate}}, unsupported).Matched
}

// listEligibleNodes answers the node list for the launch as materialized,
// and hands a PD draft to its own preview.
func (r *evaluateState) listEligibleNodes() bool {
	if requestOverrides, overrideErr := RequestContainerOverrides(r.req.ContainerOverrides); overrideErr == nil && r.placement.PD == nil {
		mount, components := previewComponentMounts(nil, r.selection.Components, nil)
		draft := evaluationLaunchRequest(evaluatePlanEnv{tenant: r.out.tenant, request: r.req, excludeDeployment: r.excludeDeployment, response: &r.resp, engine: r.eng, model: r.model, selection: r.selection, placement: r.placement, quick: r.quick, userExtraArgs: r.launch.UserResidual, servedName: r.servedName, requestOverrides: requestOverrides, modelMount: mount, componentMounts: components, templateResidual: r.launch.TemplateResidual}, nil)
		// Choosing another node also chooses its cards; explicit indexes are
		// validated by the displayed plan for the selected node, not this dropdown.
		draft.Placement.GPUIndexes = nil
		if requests, requestErr := planning.TargetRequestsForLaunch(draft); requestErr == nil {
			r.loadEligible(requests)
		}
	}
	r.loadEligible(nil)
	if r.placement.PD != nil {
		requestOverrides, _ := RequestContainerOverrides(r.req.ContainerOverrides)
		r.s.evaluatePD(evaluatePDEnv{ctx: r.ctx, out: r.out, request: r.req, excludeDeployment: r.excludeDeployment, response: &r.resp, engine: r.eng, model: r.model,
			selection: r.selection, launch: r.launch, requestOverrides: requestOverrides, servedName: r.servedName, errs: r.errs,
			targetVendor: r.targetVendor, profileNode: r.profileNode})
		return false
	}
	return true
}
