package deployment

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ContainerHostAccess judges the host access a deployment's own container
// overrides state (ADR 0129): each item the platform security setting
// container_host_access does not allow is refused, as is each environment
// key the platform owns whatever the setting says (decision 8), and each
// accepted one is warned about. stored is the deployment an edit changes, nil for a new one:
// an edit may keep the items the stored row already states (decision 6),
// read as the controller launches them (planning.LaunchSourceFromDeployment).
//
// The setting is read only when an item needs it; when it cannot be read the
// answer is an internal error, neither a refusal nor an allowance.
//
// tenant is the deployment's, the caller's for a new one. Outside the
// default tenant neither the setting nor the stored row allows anything:
// each item of TenantHostAccess, every host path and named volume among
// them, is refused (decision 9).
func (s *Service) ContainerHostAccess(tenant store.TenantID, overrides deploy.ContainerOverrides, stored *store.Deployment) ([]error, []messages.Warning, error) {
	if tenant != store.DefaultTenantID {
		var refused []error
		for _, item := range overrides.TenantHostAccess() {
			refused = append(refused, invalid(item.TenantRefusal()))
		}
		return refused, nil, nil
	}
	items := overrides.HostAccess()
	if len(items) == 0 {
		return nil, nil, nil
	}
	kept := map[string]bool{}
	if stored != nil {
		for _, item := range planning.LaunchSourceFromDeployment(stored).Overrides.HostAccess() {
			kept[item.Key()] = true
		}
	}
	var (
		refused  []error
		warnings []messages.Warning
		policy   *store.SecurityPolicy
	)
	for _, item := range items {
		if kept[item.Key()] {
			warnings = append(warnings, item.Warning())
			continue
		}
		if item.Owned {
			// The platform's own key: no setting allows it (decision 8).
			refused = append(refused, invalid(item.Refusal()))
			continue
		}
		if policy == nil {
			read, err := s.d.Store.ReadSecurityPolicy()
			if err != nil {
				return nil, nil, internal(err)
			}
			policy = &read
		}
		if policy.ContainerHostAccess {
			warnings = append(warnings, item.Warning())
		} else {
			refused = append(refused, invalid(item.Refusal()))
		}
	}
	return refused, warnings, nil
}

// DockerArgErrorFor is a refusal of a deployment's own docker args as an
// account of tenant reads it: outside the default tenant an argument that is
// no option, or an option refused there when written without a value, keeps
// the code of decision 9 (deploy.TenantDockerArgError).
func DockerArgErrorFor(tenant store.TenantID, err error) error {
	if tenant == store.DefaultTenantID {
		return err
	}
	return deploy.TenantDockerArgError(err)
}

// CheckContainerHostAccess is ContainerHostAccess for a write: the first
// refusal, or the error that kept the setting from being read. Create and
// edit call it with the request's own overrides, clone with the original's.
func (s *Service) CheckContainerHostAccess(tenant store.TenantID, overrides deploy.ContainerOverrides, stored *store.Deployment) error {
	refused, _, err := s.ContainerHostAccess(tenant, overrides, stored)
	if err != nil {
		return err
	}
	if len(refused) > 0 {
		return refused[0]
	}
	return nil
}

// CheckClonedHostAccess judges a clone: a new deployment of tenant carrying
// the original's container overrides as they are stored, so nothing is kept. An
// option the platform manages is refused too, and so is a shared memory size
// beside a template's --ipc=host: a launch does not judge either when the
// option is written after another one in the same row. So is an argument that
// is no option or an option without its value, which a launch never judges.
func (s *Service) CheckClonedHostAccess(tenant store.TenantID, original *store.Deployment) error {
	overrides := planning.LaunchSourceFromDeployment(original).Overrides
	if err := deploy.ValidateDockerArgs(overrides.DockerArgs, overrides.ShmBytes); err != nil {
		return invalid(DockerArgErrorFor(tenant, err))
	}
	if overrides.ShmBytes > 0 {
		template, err := planning.DeploymentTemplate(original)
		if err != nil {
			return internal(err)
		}
		if err := deploy.ValidateShmWithTemplate(overrides.ShmBytes, template.DockerArgs); err != nil {
			return invalid(err)
		}
	}
	return s.CheckContainerHostAccess(tenant, overrides, nil)
}

// judgeContainerHostAccess reports the request's own host access items on
// the evaluation: refused ones as field errors beside the docker args or the
// mount rows, all at once, and accepted ones as the warnings it answers. An
// edit's preview keeps what the previewed deployment states, as the edit
// would; a deployment gone is previewed as a new one. It answers false when
// the evaluation ended.
func (r *evaluateState) judgeContainerHostAccess(overrides deploy.ContainerOverrides) ([]messages.Warning, bool) {
	inDefaultTenant := r.out.tenant == store.DefaultTenantID
	if inDefaultTenant && len(overrides.HostAccess()) == 0 {
		return nil, true
	}
	var stored *store.Deployment
	if inDefaultTenant && r.excludeDeployment != 0 {
		dep, err := r.s.d.Store.GetDeployment(r.excludeDeployment)
		switch {
		case err == nil:
			stored = dep
		case !errors.Is(err, store.ErrNotFound):
			r.out.err = internal(err)
			return nil, false
		}
	}
	refused, warnings, err := r.s.ContainerHostAccess(r.out.tenant, overrides, stored)
	if err != nil {
		r.out.err = err
		return nil, false
	}
	for _, err := range refused {
		field := FieldContainerDocker
		switch {
		case containsProductCode(err, messages.ErrorMountHostPathHostAccessRefused),
			containsProductCode(err, messages.ErrorMountHostPathTenantRefused), containsProductCode(err, messages.ErrorMountVolumeTenantRefused):
			field = FieldContainerMounts
		case containsProductCode(err, messages.ErrorEnvHostAccessRefused), containsProductCode(err, messages.ErrorEnvPlatformOwnedRefused),
			containsProductCode(err, messages.ErrorEnvHostAccessTenantRefused):
			field = FieldContainerEnv
		}
		r.errs.add(field, err)
	}
	return warnings, true
}
