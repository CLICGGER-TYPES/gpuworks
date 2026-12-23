package deployment

import (
	"fmt"
	"sort"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
)

// fleetParamKeys are the parameters of a code that a caller outside the
// default tenant may not read (ADR 0136): node names, uuids, card and
// partition facts and state are visible to it; the platform's addresses,
// networks, host paths and storages are not.
var fleetParamKeys = map[string]bool{
	"address": true, "host": true, "ip": true, "interface": true,
	"network": true, "network_id": true, "storage": true, "storage_id": true, "path": true,
	// The agent's own probe output, which a partition refusal carries and
	// its English text repeats: evidence of the node, like a preflight
	// check's.
	"probe_detail": true,
}

// codeFleetParamKeys are the parameters that name the platform's networks
// or storages under one code only, where the same key means something else
// under other codes. They are removed from that code's own top-level params
// only, which is where its one producer puts them; nested params keep them.
var codeFleetParamKeys = map[string]map[string]bool{
	// expected is the compute network the other node is on.
	messages.ErrorComputeNetworkMismatch: {"expected": true},
}

// hiddenAddress stands for a peer's address in a launch preview that is
// neither the launch's own node nor its leader.
const hiddenAddress = "<address>"

// withoutFleetParams is params without fleetParamKeys at any depth (a
// reason's own reason_params, a list of holders), and without a free-text
// "detail" that spells one of the removed values or one of known (the
// answer's own addresses). It returns the values it left out, so that an
// English text spelling one of them can go too (spellsAny).
func withoutFleetParams(params map[string]any, known ...string) (map[string]any, []string) {
	return withoutCodeFleetParams("", params, known...)
}

// withoutCodeFleetParams is withoutFleetParams for the params of code, which
// also leaves out codeFleetParamKeys[code] at the top level.
func withoutCodeFleetParams(code string, params map[string]any, known ...string) (map[string]any, []string) {
	var removed []string
	var out map[string]any
	for key, value := range params {
		if fleetParamKeys[key] || codeFleetParamKeys[code][key] {
			removed = appendLeaves(removed, value)
			continue
		}
		value, dropped := withoutFleetValue(value, known)
		removed = append(removed, dropped...)
		if out == nil {
			out = make(map[string]any, len(params))
		}
		out[key] = value
	}
	if detail, ok := out["detail"].(string); ok && (spellsAny(detail, removed) || spellsAny(detail, known)) {
		delete(out, "detail")
		removed = append(removed, detail)
	}
	return out, removed
}

// withoutFleetValue walks map[string]any, []map[string]any and []any, the
// shapes code params take; no typed value reachable from a code's params
// today carries a fleet key, so other values are kept as they are.
func withoutFleetValue(value any, known []string) (any, []string) {
	switch v := value.(type) {
	case map[string]any:
		return withoutFleetParams(v, known...)
	case []map[string]any:
		out, removed := make([]map[string]any, len(v)), []string(nil)
		for i, entry := range v {
			var dropped []string
			out[i], dropped = withoutFleetParams(entry, known...)
			removed = append(removed, dropped...)
		}
		return out, removed
	case []any:
		out, removed := make([]any, len(v)), []string(nil)
		for i, entry := range v {
			var dropped []string
			out[i], dropped = withoutFleetValue(entry, known)
			removed = append(removed, dropped...)
		}
		return out, removed
	}
	return value, nil
}

// appendLeaves appends the scalar values in value, at any depth, as text.
func appendLeaves(leaves []string, value any) []string {
	switch v := value.(type) {
	case nil:
		return leaves
	case map[string]any:
		for _, entry := range v {
			leaves = appendLeaves(leaves, entry)
		}
		return leaves
	case []map[string]any:
		for _, entry := range v {
			leaves = appendLeaves(leaves, entry)
		}
		return leaves
	case []any:
		for _, entry := range v {
			leaves = appendLeaves(leaves, entry)
		}
		return leaves
	case []string:
		return append(leaves, v...)
	}
	return append(leaves, fmt.Sprint(value))
}

// spellsAny reports whether text holds one of values standing alone (a
// removed 4 is not found inside 40).
func spellsAny(text string, values []string) bool {
	for _, value := range values {
		if value != "" && replaceStandalone(text, value, "") != text {
			return true
		}
	}
	return false
}

// tenantView scrubs one evaluate answer's codes and texts; known are the
// answer's own rank and unit addresses.
type tenantView struct{ known []string }

// params is code's params without the fleet's, and text unless it spells
// one of the values left out.
func (v tenantView) params(code string, params map[string]any, text string) (map[string]any, string) {
	out, removed := withoutCodeFleetParams(code, params, v.known...)
	if spellsAny(text, removed) || spellsAny(text, v.known) {
		text = ""
	}
	return out, text
}

func (v tenantView) reason(r dto.ScheduleReason) dto.ScheduleReason {
	r.Params, r.Message = v.params(r.Code, r.Params, r.Message)
	// A plan that failed says so in the error's own words, which may spell
	// a template's mounts or another of the platform's paths.
	if r.Code == reasonPlanFailed && r.Message != "" {
		r.Message = tenantRefusalText
	}
	return r
}

func (v tenantView) reasonPtr(r *dto.ScheduleReason) *dto.ScheduleReason {
	if r == nil {
		return nil
	}
	out := v.reason(*r)
	return &out
}

func (v tenantView) schedulerReason(r scheduler.Reason) scheduler.Reason {
	r.Params, r.Message = v.params(r.Code, r.Params, r.Message)
	return r
}

func (v tenantView) warning(w messages.Warning) messages.Warning {
	w.Params, _ = withoutCodeFleetParams(w.Code, w.Params, v.known...)
	return w
}

// tenantEvaluateView is the evaluate answer for a caller outside the
// default tenant (ADR 0136): it keeps the nodes' names, uuids, card and
// partition facts and state, the plan and the launch, and leaves out the
// platform's addresses, host paths, storages and docker arguments, the
// plan's explanation, the agents' own evidence, and the sleep suggestions
// that name other tenants' deployments.
func tenantEvaluateView(resp *dto.EvaluateResponse) {
	if resp == nil {
		return
	}
	addresses := evaluateAddresses(resp)
	v := tenantView{known: addresses}
	resp.Eviction, resp.Diagnostics = nil, nil
	for i := range resp.Candidates {
		c := &resp.Candidates[i]
		c.Reason = v.reason(c.Reason)
		c.Plan = v.plan(c.Plan)
	}
	for i := range resp.EligibleNodes {
		for j := range resp.EligibleNodes[i].Reasons {
			resp.EligibleNodes[i].Reasons[j] = v.reason(resp.EligibleNodes[i].Reasons[j])
		}
	}
	if cards := resp.GPUCandidates; cards != nil {
		for i := range cards.Items {
			cards.Items[i].Reason = v.reasonPtr(cards.Items[i].Reason)
			cards.Items[i].Note = v.reasonPtr(cards.Items[i].Note)
		}
	}
	// The form refuses a multi-node submit until the preflight is ok; the
	// checks keep their codes, without the agents' own evidence.
	if p := resp.Preflight; p != nil {
		for i := range p.Checks {
			check := &p.Checks[i]
			check.Params, check.Message = v.params(check.Code, check.Params, check.Message)
			check.Evidence = ""
		}
	}
	// The pool's dGPU backend gates an automatic draft's memory quota in the
	// form; the probe of the node it was read from is the node's.
	if c := resp.PoolPartitionCapability; c != nil {
		resp.PoolPartitionCapability = &proto.PartitionCapability{Backend: c.Backend, DisplayName: c.DisplayName, Vendor: c.Vendor,
			Maturity: c.Maturity, Status: c.Status, ReasonCode: c.ReasonCode}
	}
	if node := resp.SelectedNode; node != nil {
		for i := range node.Reasons {
			node.Reasons[i] = v.reason(node.Reasons[i])
		}
	}
	resp.Plan = v.plan(resp.Plan)
	// The template's weight sources and the image stay; where the model
	// lies or would be saved, and each node's cache, are the platform's.
	if a := resp.Acquisition; a != nil {
		resp.Acquisition = &dto.AcquisitionResult{Providers: a.Providers, Image: dto.AcquisitionImage{Image: a.Image.Image, Options: a.Image.Options}}
	}
	for i := range resp.Warnings {
		resp.Warnings[i] = v.warning(resp.Warnings[i])
	}
	if p := resp.PriorityScheduling; p != nil && p.Refusal != nil {
		refusal := v.warning(*p.Refusal)
		eligibility := *p
		eligibility.Refusal = &refusal
		resp.PriorityScheduling = &eligibility
	}
	for i := range resp.Errors {
		resp.Errors[i].Params, _ = withoutCodeFleetParams(resp.Errors[i].Code, resp.Errors[i].Params, addresses...)
	}
	// Each launch preview keeps its commands, with its own node's address
	// and its leader's written as the platform variables the server fills in
	// at create, and any other peer's hidden.
	// The top-level launch is rank 0's, or a PD draft's first unit's.
	self, leader := "", ""
	if len(resp.RankCommands) > 0 {
		self = resp.RankCommands[0].RankAddress
		leader = self
	} else if resp.PD != nil && len(resp.PD.Roles) > 0 && len(resp.PD.Roles[0].Units) > 0 {
		self = resp.PD.Roles[0].Units[0].Address
	}
	hide := launchHider(addresses, self, leader)
	resp.DockerArgs = nil
	resp.Mounts = tenantMounts(resp.Mounts)
	hideLaunch(hide, resp.Entrypoint, resp.Argv, resp.Command, resp.PreStartArgv)
	resp.PreStartScript = hide(resp.PreStartScript)
	hideEnv(hide, resp.Env, resp.EnvLayers)
	for i := range resp.RankCommands {
		rank := &resp.RankCommands[i]
		hide := launchHider(addresses, rank.RankAddress, leader)
		rank.RankAddress, rank.DockerArgs = "", nil
		rank.NetworkInterface, rank.RDMARails = "", nil
		rank.Mounts = tenantMounts(rank.Mounts)
		hideLaunch(hide, rank.Entrypoint, rank.Argv, rank.Command, rank.PreStartArgv)
		rank.PreStartScript = hide(rank.PreStartScript)
		hideEnv(hide, rank.Env, rank.EnvLayers)
	}
	if resp.PD != nil {
		for i := range resp.PD.Roles {
			v.units(addresses, "", resp.PD.Roles[i].Units)
		}
	}
}

// evaluateAddresses are the rank and PD unit addresses an answer names.
func evaluateAddresses(resp *dto.EvaluateResponse) []string {
	seen := map[string]bool{}
	var out []string
	add := func(address string) {
		if address != "" && !seen[address] {
			seen[address] = true
			out = append(out, address)
		}
	}
	for _, rank := range resp.RankCommands {
		add(rank.RankAddress)
	}
	var units func([]dto.EvaluatePDUnit)
	units = func(list []dto.EvaluatePDUnit) {
		for _, unit := range list {
			add(unit.Address)
			units(unit.Followers)
		}
	}
	if resp.PD != nil {
		for _, role := range resp.PD.Roles {
			units(role.Units)
		}
	}
	return out
}

// launchHider writes self's address as ${GPUWORKS_NODE_ADDR}, leader's as
// ${GPUWORKS_MASTER_ADDR} (rank 0 is its own group's master), and every
// other address of the answer as hiddenAddress. A launch with no leader
// passes "".
func launchHider(addresses []string, self, leader string) func(string) string {
	variables := make(map[string]string, len(addresses))
	for _, address := range addresses {
		variables[address] = hiddenAddress
	}
	if self != "" {
		variables[self] = "${" + placement.VariablePrefix + placement.VarNodeAddr + "}"
	}
	if leader != "" {
		variables[leader] = "${" + placement.VariablePrefix + placement.VarMasterAddr + "}"
	}
	return addressHider(variables)
}

// plan is the schedule plan without its explanation, whose rejected cards
// and topology are the node's, and with its codes scrubbed.
func (v tenantView) plan(plan any) any {
	var result scheduler.Result
	switch p := plan.(type) {
	case scheduler.Result:
		result = p
	case *scheduler.Result:
		if p == nil {
			return plan
		}
		result = *p
	default:
		return plan
	}
	view := tenantSchedule{OK: result.OK, Message: v.schedulerReason(result.Message)}
	if result.Plan != nil {
		chosen := *result.Plan
		chosen.Reasons = make([]scheduler.Reason, len(result.Plan.Reasons))
		for i, reason := range result.Plan.Reasons {
			chosen.Reasons[i] = v.schedulerReason(reason)
		}
		view.Plan = &chosen
	}
	return view
}

// tenantSchedule is scheduler.Result without Explain.
type tenantSchedule struct {
	Plan    *scheduler.Plan  `json:"plan"`
	OK      bool             `json:"ok"`
	Message scheduler.Reason `json:"message"`
}

// units scrubs PD units: a unit leads its followers, so its address is
// their ${GPUWORKS_MASTER_ADDR}; leader is "" for a role's units.
func (v tenantView) units(addresses []string, leader string, units []dto.EvaluatePDUnit) {
	for i := range units {
		unit := &units[i]
		hide := launchHider(addresses, unit.Address, leader)
		v.units(addresses, unit.Address, unit.Followers)
		unit.Address, unit.DockerArgs = "", nil
		unit.Mounts = tenantMounts(unit.Mounts)
		switch reason := unit.Reason.(type) {
		case scheduler.Reason:
			unit.Reason = v.schedulerReason(reason)
		case *scheduler.Reason:
			if reason != nil {
				r := v.schedulerReason(*reason)
				unit.Reason = &r
			}
		case messages.Warning:
			unit.Reason = v.warning(reason)
		}
		hideLaunch(hide, unit.Entrypoint, unit.Argv, unit.Command)
		hideEnv(hide, unit.Env, nil)
	}
}

// tenantMounts keeps where each mount lands in the container and leaves out
// the host path and the volume it comes from.
func tenantMounts(mounts []dto.EvaluateMount) []dto.EvaluateMount {
	if mounts == nil {
		return nil
	}
	out := make([]dto.EvaluateMount, len(mounts))
	for i, mount := range mounts {
		out[i] = dto.EvaluateMount{Target: mount.Target, ReadOnly: mount.ReadOnly, SizeHint: mount.SizeHint, Purpose: mount.Purpose}
	}
	return out
}

func hideLaunch(hide func(string) string, lists ...[]string) {
	for _, list := range lists {
		for i := range list {
			list[i] = hide(list[i])
		}
	}
}

func hideEnv(hide func(string) string, env map[string]string, layers *dto.EnvLayers) {
	for key, value := range env {
		env[key] = hide(value)
	}
	if layers != nil {
		for _, layer := range []map[string]string{layers.System, layers.Template, layers.User} {
			for key, value := range layer {
				layer[key] = hide(value)
			}
		}
	}
}

// addressHider replaces each address in a string with its variable, only
// where the address stands alone (10.0.0.1 is not replaced inside
// 10.0.0.12).
func addressHider(addresses map[string]string) func(string) string {
	if len(addresses) == 0 {
		return func(s string) string { return s }
	}
	ordered := make([]string, 0, len(addresses))
	for address := range addresses {
		ordered = append(ordered, address)
	}
	// Longer addresses first, so one that contains another is replaced whole.
	sort.Slice(ordered, func(i, j int) bool {
		if len(ordered[i]) != len(ordered[j]) {
			return len(ordered[i]) > len(ordered[j])
		}
		return ordered[i] < ordered[j]
	})
	return func(s string) string {
		for _, address := range ordered {
			s = replaceStandalone(s, address, addresses[address])
		}
		return s
	}
}

func replaceStandalone(s, old, replacement string) string {
	var b strings.Builder
	for {
		i := strings.Index(s, old)
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		end := i + len(old)
		if (i > 0 && addressByte(s[i-1])) || (end < len(s) && addressByte(s[end])) {
			b.WriteString(s[:end])
		} else {
			b.WriteString(s[:i])
			b.WriteString(replacement)
		}
		s = s[end:]
	}
}

func addressByte(c byte) bool {
	return c == '.' || c == '-' || c == '_' || ('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}
