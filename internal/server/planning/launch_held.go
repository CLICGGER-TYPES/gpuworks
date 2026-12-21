package planning

import (
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// A launch that neither waits for holders (launchYield) nor is kept off
// sleepers' cards (launchReserved) may still not fit only because awake
// deployments hold its cards and yield policy keeps them there: the launch
// never yields, so it waits for no one, or a holder never yields to it.
// launchHeld names them so the deploy form can say which policy to change,
// rather than reading as cards in use. Only the form's evaluation asks for it
// (Input.ExplainHolders); the controller's refusal does not pay for it.

// LaunchHeld is a launch that would fit were the awake deployments on the
// cards it would take asleep, when yield policy keeps it from waiting for
// them: the cards and each holding deployment once.
type LaunchHeld struct {
	GPUIndexes []int
	Holders    []HeldBy
	// Tenant is the tenant the launch is for (Input.Tenant): HeldRefusal
	// names only its holders.
	Tenant store.TenantID
}

// HeldBy is an awake deployment on cards a launch would take, with its yield
// policy (never for one that does not share cards) and its tenant, which its
// instance stores.
type HeldBy struct {
	DeploymentID uint
	Deployment   string
	Policy       yieldpolicy.Policy
	Tenant       store.TenantID
}

// launchHeld re-plans req with every awake instance among insts (the
// node's) asleep but the launching deployment's own (launching, zero for a
// newcomer), as launchYield does with those that share; nil when the launch
// would not fit even so, or yield policy is not what keeps it off: a launch
// that never yields is held only when a holder would yield to one that
// shares, and one that shares only when a holder does not yield to it (else
// launchYield has it). Holders' policies come from the cached sharing
// deployments; only the names of the ones that never yield are read, by id.
func launchHeld(st launchHeldReader, node *store.Node, insts []store.Instance, launching uint, policy string, req scheduler.Request, dtypeOK bool, dtypeReason string, view ledgerView) *LaunchHeld {
	if isNilReader(st) {
		return nil
	}
	if policy == "" {
		policy = yieldpolicy.Never
	}
	var awake []*store.Instance
	asleep := map[string]bool{}
	for i := range insts {
		in := &insts[i]
		if (launching != 0 && in.DeploymentID == launching) || view.excludes(in) || !HoldsCardsAwake(in) {
			continue
		}
		if InstanceSleepIntent(in) == 0 {
			awake = append(awake, in)
		}
		asleep[in.UUID] = true
	}
	if len(awake) == 0 {
		return nil
	}
	view.alsoAsleep = func(in *store.Instance) bool { return asleep[in.UUID] }
	snap := nodeSnapshot(st, node, dtypeOK, dtypeReason, view)
	result := scheduler.Schedule(req, snap)
	if !result.OK || result.Plan == nil {
		return nil
	}
	sharing := sharingByID(st)
	var ids, unshared []uint
	seen := map[uint]bool{}
	tenants := map[uint]store.TenantID{}
	for _, in := range instancesOnCards(awake, result.Plan) {
		if seen[in.DeploymentID] {
			continue
		}
		seen[in.DeploymentID] = true
		tenants[in.DeploymentID] = in.TenantID
		ids = append(ids, in.DeploymentID)
		if sharing[in.DeploymentID] == nil {
			unshared = append(unshared, in.DeploymentID)
		}
	}
	names, err := st.DeploymentNames(unshared)
	if err != nil {
		return nil
	}
	out := &LaunchHeld{GPUIndexes: result.Plan.GPUIndexes}
	held := false
	for _, id := range ids {
		h := HeldBy{DeploymentID: id, Deployment: names[id].Name, Policy: yieldpolicy.Policy{Yield: yieldpolicy.Never}}
		if dep := sharing[id]; dep != nil {
			h = HeldBy{DeploymentID: id, Deployment: dep.Name, Policy: dep.Policy()}
		}
		h.Tenant = tenants[id]
		if policy == yieldpolicy.Never {
			held = held || h.Policy.Yield != yieldpolicy.Never
		} else {
			held = held || !yieldpolicy.SharesCardsWith(policy, h.Policy.Yield)
		}
		out.Holders = append(out.Holders, h)
	}
	if !held {
		return nil
	}
	return out
}

// HeldRefusal is the refusal of a launch of policy that awake deployments
// keep off node's cards by yield policy. A launch that never yields is
// does_not_wait_for_yield: holders are the deployments that would yield to
// one that shares, blockers those that never yield. One that shares is
// held_by_non_yielding: blockers are the deployments that do not yield to it,
// holders the ones that do, each with the terms it gives way on
// (yieldpolicy.TermsOf), as waiting_for_yield names them. Every entry names
// its deployment's yield policy.
//
// Cards are shared by every tenant, but a refusal names only the deployments
// of the launch's tenant (held.Tenant): those of other tenants are counted in
// other_tenants, set only when there are any, so an installation with one
// tenant answers as before (ADR 0099 decision 7).
func HeldRefusal(node *store.Node, policy yieldpolicy.Policy, held *LaunchHeld) scheduler.Reason {
	if policy.Yield == "" {
		policy.Yield = yieldpolicy.Never
	}
	holders, blockers := []map[string]any{}, []map[string]any{}
	others := 0
	for _, h := range held.Holders {
		if !SameTenant(h.Tenant, held.Tenant) {
			others++
			continue
		}
		entry := map[string]any{"deployment": h.Deployment, "policy": h.Policy.Yield}
		switch {
		case policy.Yield == yieldpolicy.Never && h.Policy.Yield != yieldpolicy.Never:
			holders = append(holders, entry)
		case policy.Yield != yieldpolicy.Never && yieldpolicy.SharesCardsWith(policy.Yield, h.Policy.Yield):
			addTerms(entry, yieldpolicy.TermsOf(h.Policy, policy))
			holders = append(holders, entry)
		default:
			blockers = append(blockers, entry)
		}
	}
	code := scheduler.ReasonHeldByNonYielding
	if policy.Yield == yieldpolicy.Never {
		code = scheduler.ReasonDoesNotWaitForYield
	}
	params := map[string]any{"node": node.DisplayName(), "gpus": held.GPUIndexes, "holders": holders, "blockers": blockers}
	if others > 0 {
		params["other_tenants"] = others
	}
	return scheduler.Reason{Code: code, Params: params}
}

// SameTenant reports whether two tenants are one, zero reading as the
// default tenant: a launch or wake whose tenant was not stated is the
// default tenant's, as every row is while it is the only one.
func SameTenant(a, b store.TenantID) bool {
	if a == 0 {
		a = store.DefaultTenantID
	}
	if b == 0 {
		b = store.DefaultTenantID
	}
	return a == b
}
