package deployment

import (
	"math/rand/v2"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Cloning is a deployment about to be copied (POST
// /api/v1/deployments/{id}/clone): Clone reads the original, Create writes
// the copy. The copy is a deployment of its own, made here beside Create so
// that every deployment the server makes comes from one of these two use
// cases.
type Cloning struct {
	s        *Service
	caller   Caller
	original *store.Deployment
}

// Clone reads the deployment to copy in the caller's tenant; store.ErrNotFound
// when there is none, or it is another tenant's, and a conflict when it may
// not be copied (CloneRefusal).
func (s *Service) Clone(caller Caller, id uint) (*Cloning, error) {
	if err := caller.check(); err != nil {
		return nil, err
	}
	original, err := s.d.Store.InTenant(caller.Tenant).Deployment(id)
	if err != nil {
		return nil, err
	}
	refusal, err := s.CloneRefusalOf(original)
	if err != nil {
		return nil, err
	}
	if refusal != "" {
		return nil, conflict(productError(refusal, "a deployment of a market template cannot be cloned; deploy the template again", nil))
	}
	return &Cloning{s: s, caller: caller, original: original}, nil
}

// CloneRefusal is why a deployment cannot be cloned, as it is or modified;
// "" when it can. A managed one (store.ManagedDeploymentsAcrossTenants) was
// launched on an evaluation whose risks its owner confirmed. A copy is a new
// deployment and carries no confirmation, so it is made from the template,
// where the release is checked and the risks are confirmed again.
func CloneRefusal(managed bool) string {
	if managed {
		return messages.ErrorDeploymentCloneManaged
	}
	return ""
}

// CloneRefusalOf is CloneRefusal of one stored deployment.
func (s *Service) CloneRefusalOf(dep *store.Deployment) (string, error) {
	managed, err := s.d.Store.ManagedDeploymentsAcrossTenants([]*store.Deployment{dep})
	if err != nil {
		return "", internal(err)
	}
	return CloneRefusal(managed[dep.ID]), nil
}

// Create writes the copy: active and awake, named "<name>-clone" and served
// under the original's served name with a fresh suffix, or named and served
// as name when it is not blank. Host access the original's container options
// state is judged again, as for a new deployment. The copy runs where the original may: its
// node requirements are rows of their own, which copying the row does not
// carry, so they are read and written with it. The copy is owned by the
// caller, not by the original's owner (ADR 0099 decision 3): otherwise an
// account could charge its copy to another account's limits and metering,
// and a copy of a deployment from before owners (owner 0) would charge
// none.
func (c *Cloning) Create(name string) (*store.Deployment, error) {
	clone := *c.original
	clone.ID = 0
	clone.OwnerAccountID = c.caller.Account
	clone.Name = c.original.Name + "-clone"
	clone.ServedName = withServedNameSuffix(c.original.ServedName)
	clone.State = store.DeployActive
	clone.DesiredSleep = 0
	clone.CreatedAt = time.Time{}
	clone.UpdatedAt = time.Time{}
	if name = strings.TrimSpace(name); name != "" {
		clone.Name = name
		clone.ServedName = name
	}
	if err := validateNames(clone.Name, clone.ServedName); err != nil {
		return nil, invalid(err)
	}
	// A clone is a new deployment: host access the original states is
	// judged by the security setting, not kept (ADR 0129 decision 6).
	if err := c.s.CheckClonedHostAccess(c.caller.Tenant, c.original); err != nil {
		return nil, err
	}
	reqs, err := c.s.d.Store.DeploymentRequirements(c.original.ID)
	if err != nil {
		return nil, CreateRowError(err)
	}
	// A copy is a new deployment of the caller's tenant: its count limits
	// judge it as a create (ADR 0102 decision 3.1).
	if c.s.limited(c.caller.Tenant) {
		ask, err := c.s.intentAsk(&clone, nil, reqs, max(clone.Replicas, 1), true)
		if err != nil {
			return nil, err
		}
		if err := c.s.refuseCounts(c.caller.Tenant, ask); err != nil {
			return nil, err
		}
	}
	tenant, rowError := c.s.deploymentInserts(c.caller.Tenant)
	created, err := tenant.CreateDeploymentWithRequirements(&clone, reqs)
	if err != nil {
		return nil, rowError(err)
	}
	return created, nil
}

const servedNameSuffixAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// withServedNameSuffix gives a name a random four-character suffix, the same
// shape the deploy form proposes, so a copy of a deployment does not ask for
// the served name its original holds.
func withServedNameSuffix(name string) string {
	suffix := make([]byte, 4)
	for i := range suffix {
		suffix[i] = servedNameSuffixAlphabet[rand.IntN(len(servedNameSuffixAlphabet))]
	}
	return name + "-" + string(suffix)
}
