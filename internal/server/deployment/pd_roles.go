package deployment

import (
	"errors"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// PDReader reads a deployment in the caller's tenant; *store.TenantStore is
// one.
type PDReader interface {
	Deployment(id uint) (*store.Deployment, error)
}

// PDScaling judges and writes an update of a PD deployment's roles;
// planning.Scaling is one.
type PDScaling interface {
	ApplyPDUpdate(dep *store.Deployment, current *planning.PDPlacement, update planning.PDUpdate) (*planning.PDPlacement, error)
}

// PDChanges is the use case of scaling a running PD deployment's roles and
// setting its fallback.
type PDChanges struct {
	read    PDReader
	events  ReplicaEvents
	scaling PDScaling
}

// NewPDChanges is the PD change use case over a tenant's reads, the
// timeline and the scaling that writes the roles.
func NewPDChanges(read PDReader, events ReplicaEvents, scaling PDScaling) *PDChanges {
	return &PDChanges{read: read, events: events, scaling: scaling}
}

// PDChange is the change of one PD deployment that was found.
type PDChange struct {
	c       *PDChanges
	dep     *store.Deployment
	current *planning.PDPlacement
}

// Of finds the PD deployment to change, so a caller can answer that there is
// none before it reads the change. Any failure to read it is KindNotFound, a
// placement that does not parse KindInternal, and a deployment that is not
// PD KindInvalid.
func (c *PDChanges) Of(deploymentID uint) (*PDChange, error) {
	dep, err := c.read.Deployment(deploymentID)
	if err != nil {
		return nil, notFound(err)
	}
	placement, err := planning.ParsePlacement(dep.Placement)
	if err != nil {
		return nil, internal(err)
	}
	if placement.PD == nil {
		return nil, invalid(productError(messages.ErrorPDNotPD, "deployment is not PD disaggregated", nil))
	}
	return &PDChange{c: c, dep: dep, current: placement.PD}, nil
}

// Apply writes the update, records each role whose unit count changed on the
// deployment's timeline as actor's order (nobody's when empty), and returns
// the deployment as it is afterwards. Removed units drain before their
// instances stop; a role the mode may empty (prefill) may go to zero and
// come back. update.Roles gets the nodes the platform picks filled in.
//
// limit, when not nil, is the refusal of a server that refuses growth (ADR
// 0131 decision 3): more units, or units with more cards, are refused with
// it, as KindForbidden; fewer and the fallback are served. A refused update
// writes and records nothing.
func (p *PDChange) Apply(update planning.PDUpdate, limit *messages.ProductError, actor string) (*store.Deployment, error) {
	if limit != nil && planning.PDUpdateGrows(p.current, update.Roles) {
		return nil, forbidden(limit)
	}
	next, err := p.c.scaling.ApplyPDUpdate(p.dep, p.current, update)
	if err != nil {
		return nil, pdUnwritten(err)
	}
	roles := make([]string, 0, len(update.Roles))
	for role := range update.Roles {
		roles = append(roles, role)
	}
	slices.Sort(roles)
	for _, role := range roles {
		if from, to := len(p.current.Units(role)), len(next.Units(role)); from != to {
			recordReplicasChanged(p.c.events, p.dep, map[string]any{"role": role, "from": from, "to": to}, actor)
		}
	}
	updated, err := p.c.read.Deployment(p.dep.ID)
	if err != nil {
		return nil, internal(err)
	}
	return updated, nil
}

// pdUnwritten is a PD update that was not written. The write happens only
// while the placement is still the one read and judged
// (store.SetDeploymentPlacement): another write in between is refused as the
// replica count's is, to be read again and retried; a deployment deleted in
// between is KindNotFound; anything else is the scaling's own answer.
func pdUnwritten(err error) error {
	switch {
	case errors.Is(err, store.ErrStateChanged):
		return replicasChangedMeanwhile()
	case errors.Is(err, store.ErrNotFound):
		return notFound(err)
	}
	return scalingRefused(err)
}
