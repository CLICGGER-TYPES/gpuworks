package deployment

import (
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// yieldPolicyRefusal is the refusal of a policy other than never for a
// deployment that may hold none, nil when the policy is allowed: refusal is
// the deployment's planning.YieldPolicyRefusal code, engine its engine.
func yieldPolicyRefusal(p yieldpolicy.Policy, refusal, engine string) error {
	switch {
	case p.Yield == yieldpolicy.Never || refusal == "":
		return nil
	case refusal == messages.ErrorYieldPolicyShape:
		return productError(refusal, "only a single-node deployment shares its cards by yield policy", nil)
	default:
		return sleepRefusalError(&planning.SleepRefusal{Code: refusal, Params: map[string]any{"engine": engine}})
	}
}

// YieldPolicyChange is a change's answer: the policy as set, and by name the
// other idle-policy deployments on the same cards when it is idle.
type YieldPolicyChange struct {
	Policy         yieldpolicy.Policy
	IdleNeighbours []string
}

// SetYieldPolicy sets how the deployment shares its GPUs with others and the
// parameters that go with it (docs/explanation/service-levels.md). A policy
// other than never needs a deployment planning.YieldPolicyRefusal allows: one
// that can sleep, single-node and not PD. Two idle-policy deployments may
// share cards, but neither gives way to the other while busy, so the answer
// names the others.
func (s *Settings) SetYieldPolicy(req dto.YieldPolicyRequest) (*YieldPolicyChange, error) {
	p, v := req.Parse()
	if v != nil {
		return nil, invalid(yieldPolicyViolation(v))
	}
	if err := yieldPolicyRefusal(p, planning.YieldPolicyRefusal(s.dep), s.dep.Engine); err != nil {
		return nil, invalid(err)
	}
	if err := s.c.store.SetDeploymentYieldPolicy(s.dep.ID, p); err != nil {
		return nil, internal(err)
	}
	change := &YieldPolicyChange{Policy: p}
	if p.Yield == yieldpolicy.Idle {
		neighbours, err := s.idleNeighbours()
		if err != nil {
			return nil, internal(err)
		}
		change.IdleNeighbours = neighbours
	}
	return change, nil
}

// idleNeighbours names the other idle-policy deployments of the deployment's
// tenant with an instance on one of its cards. Cards are shared across
// tenants (ADR 0099 decision 6), but another tenant's deployment is never
// named to this one: its name is that tenant's (ADR 0099 decision 3). The
// neighbours' instances are read in one statement, in the deployment's
// tenant.
func (s *Settings) idleNeighbours() ([]string, error) {
	mine, err := s.c.read.InstancesForDeployment(s.dep.ID)
	if err != nil {
		return nil, err
	}
	cards := planning.InstanceCards(mine)
	if len(cards) == 0 {
		return nil, nil
	}
	sharing, err := s.c.store.SharingDeployments()
	if err != nil {
		return nil, err
	}
	names := map[uint]string{}
	var ids []uint
	for i := range sharing {
		other := &sharing[i]
		if other.ID == s.dep.ID || other.TenantID != s.dep.TenantID || !yieldpolicy.IdleNeighbours(yieldpolicy.Idle, other.YieldPolicy) {
			continue
		}
		names[other.ID] = other.Name
		ids = append(ids, other.ID)
	}
	insts, err := s.c.read.InstancesForDeployments(ids)
	if err != nil {
		return nil, err
	}
	byDeployment := map[uint][]store.Instance{}
	for _, in := range insts {
		byDeployment[in.DeploymentID] = append(byDeployment[in.DeploymentID], in)
	}
	var out []string
	for _, id := range ids {
		for card := range planning.InstanceCards(byDeployment[id]) {
			if cards[card] {
				out = append(out, names[id])
				break
			}
		}
	}
	return out, nil
}

// createYieldPolicy is the policy a new deployment is stored with: never when
// the request states none. It checks it as Settings.SetYieldPolicy checks a change.
func createYieldPolicy(req dto.DeployRequest, engine string, pd bool) (yieldpolicy.Policy, error) {
	if req.YieldPolicy == nil {
		return yieldpolicy.Policy{Yield: yieldpolicy.Never}, nil
	}
	p, v := req.YieldPolicy.Parse()
	if v != nil {
		return p, yieldPolicyViolation(v)
	}
	return p, yieldPolicyRefusal(p, planning.DraftYieldPolicyRefusal(req.Sleepable, engine, req.NNodes, pd), engine)
}

// ValidateEditYieldPolicy directs changes to the deployment's yield policy
// endpoint. The create-shaped draft does not edit that policy.
func ValidateEditYieldPolicy(stated *dto.YieldPolicyRequest, field string) error {
	if stated == nil {
		return nil
	}
	const use = "PUT /api/v1/deployments/{id}/yield-policy"
	return productError(messages.ErrorRequestFieldMisplaced, "change the deployment's yield policy with "+use,
		map[string]any{"field": field, "use": use})
}

// requestYield is the yield policy a request states, for the placement
// previews that must not refuse what the create would: never when it states
// none or a malformed one.
func requestYield(stated *dto.YieldPolicyRequest) string {
	if stated == nil {
		return yieldpolicy.Never
	}
	if p, v := stated.Parse(); v == nil {
		return p.Yield
	}
	return yieldpolicy.Never
}
