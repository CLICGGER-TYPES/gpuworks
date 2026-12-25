package deployment

import (
	"fmt"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// Bounds of a deployment's node replacement wait, in seconds; 0 never moves
// its replicas.
const (
	nodeReplaceMinSec = 60
	nodeReplaceMaxSec = 7 * 24 * 3600
)

// SettingsReader reads deployments and their instances in the caller's
// tenant; *store.TenantStore is one.
type SettingsReader interface {
	Deployment(id uint) (*store.Deployment, error)
	InstancesForDeployment(depID uint) ([]store.Instance, error)
	InstancesForDeployments(ids []uint) ([]store.Instance, error)
}

// SettingsStore reads what is not one tenant's, a model and the deployments
// that share cards, and writes the settings; *store.Store is one. It does
// not check the tenant: a deployment reaches it only after the
// SettingsReader found it.
type SettingsStore interface {
	GetModel(id uint) (*store.Model, error)
	SharingDeployments() ([]store.Deployment, error)

	SetDeploymentRoutingPolicy(id uint, policy string) error
	SetDeploymentHealthCheck(id uint, enabled bool, thresholdSec int) error
	SetDeploymentTokenize(id uint, enabled bool) error
	SetDeploymentNodeReplaceAfter(id uint, afterSec int) error
	SetDeploymentYieldPolicy(id uint, p yieldpolicy.Policy) error
	SetDeploymentUnitsAuto(id uint, auto bool, from, placement string) error
}

// SettingChanges is the use cases that change one setting of a deployment
// and restart nothing: routing, health check, tokenize, node replacement,
// yield policy and placement mode. They need the store alone.
type SettingChanges struct {
	read  SettingsReader
	store SettingsStore
}

// NewSettingChanges is the setting use cases over a tenant's reads and the
// store's shared reads and writes.
func NewSettingChanges(read SettingsReader, st SettingsStore) *SettingChanges {
	return &SettingChanges{read: read, store: st}
}

// Settings is the settings of one deployment that was found.
type Settings struct {
	c   *SettingChanges
	dep *store.Deployment
}

// Of finds the deployment whose setting is changed, so a caller can answer
// that it does not exist before it reads the change. Any failure to read it
// is KindNotFound.
func (c *SettingChanges) Of(deploymentID uint) (*Settings, error) {
	dep, err := c.read.Deployment(deploymentID)
	if err != nil {
		return nil, notFound(err)
	}
	return &Settings{c: c, dep: dep}, nil
}

// SetRoutingPolicy sets how the gateway picks a replica; an empty policy is
// the default one. It answers the deployment under the new policy.
func (s *Settings) SetRoutingPolicy(policy string) (*store.Deployment, error) {
	policy = deploy.NormalizeRoutingPolicy(policy)
	if !deploy.ValidRoutingPolicy(policy) {
		return nil, invalid(productError(messages.ErrorRoutingPolicyInvalid, "routing_policy is invalid", map[string]any{"routing_policy": policy}))
	}
	if err := s.c.store.SetDeploymentRoutingPolicy(s.dep.ID, policy); err != nil {
		return nil, internal(err)
	}
	s.dep.RoutingPolicy = policy
	return s.dep, nil
}

// SetHealthCheck turns the health check on or off and sets how long a check
// waits; a threshold of 0 keeps the stored one. Only a model the checker can
// probe has it turned on; a model that cannot be read is not one. The next
// round of checks follows the change. It answers the deployment under it.
func (s *Settings) SetHealthCheck(req dto.HealthCheckRequest) (*store.Deployment, error) {
	threshold := s.dep.HealthCheckThresholdSec
	if req.ThresholdSec != 0 {
		if !store.ValidHealthCheckThresholdSec(req.ThresholdSec) {
			return nil, invalid(healthThresholdError(req.ThresholdSec))
		}
		threshold = req.ThresholdSec
	}
	if req.Enabled {
		model, _ := s.c.store.GetModel(s.dep.ModelID)
		if !HealthCheckable(model) {
			return nil, invalid(healthUncheckableError())
		}
	}
	if err := s.c.store.SetDeploymentHealthCheck(s.dep.ID, req.Enabled, threshold); err != nil {
		return nil, internal(err)
	}
	s.dep.HealthCheck, s.dep.HealthCheckThresholdSec = req.Enabled, threshold
	return s.dep, nil
}

// SetTokenize sets whether the gateway forwards the tokenize routes to the
// deployment's engine; the request must say which. It answers the deployment
// under the change.
func (s *Settings) SetTokenize(req dto.TokenizeRequest) (*store.Deployment, error) {
	if req.Enabled == nil {
		return nil, invalid(productError(messages.ErrorFieldInvalid, "enabled is required", map[string]any{
			"field":  "enabled",
			"detail": "enabled must be true or false",
		}))
	}
	if err := s.c.store.SetDeploymentTokenize(s.dep.ID, *req.Enabled); err != nil {
		return nil, internal(err)
	}
	s.dep.TokenizeDisabled = !*req.Enabled
	return s.dep, nil
}

// SetNodeReplacement sets how long a node running one of the deployment's
// replicas may stay offline before the replica moves to another node.
func (s *Settings) SetNodeReplacement(req dto.NodeReplacement) error {
	if req.AfterSec != 0 && (req.AfterSec < nodeReplaceMinSec || req.AfterSec > nodeReplaceMaxSec) {
		return invalid(productError(messages.ErrorNodeReplacementInvalid, fmt.Sprintf("after_sec is 0 (never) or %d to %d", nodeReplaceMinSec, nodeReplaceMaxSec), map[string]any{"minimum": nodeReplaceMinSec, "maximum": nodeReplaceMaxSec}))
	}
	if err := s.c.store.SetDeploymentNodeReplaceAfter(s.dep.ID, req.AfterSec); err != nil {
		return internal(err)
	}
	return nil
}
