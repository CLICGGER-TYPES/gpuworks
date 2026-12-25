package kubefake

import (
	"fmt"
	"slices"

	"gpuworks.ai/gpuworks/internal/agent/runtime/kube/kubeapi"
)

// podSecurityRefusal is the message a pod with a container of
// securityContextRefusal is refused with, "" when there is none.
func podSecurityRefusal(p kubeapi.Pod) string {
	for i, c := range p.Spec.Containers {
		annotation := p.Metadata.Annotations["container.apparmor.security.beta.kubernetes.io/"+c.Name]
		if refusal := securityContextRefusal(c.SecurityContext, annotation); refusal != "" {
			return fmt.Sprintf("Pod %q is invalid: spec.containers[%d].%s", p.Metadata.Name, i, refusal)
		}
	}
	return ""
}

// securityContextRefusal is what the API server's validation says about the
// security context of a container being created, "" when it accepts it
// (pkg/apis/core/validation, Kubernetes 1.34). annotation is the container's
// deprecated AppArmor annotation, which has to agree with the field.
func securityContextRefusal(sc *kubeapi.SecurityContext, annotation string) string {
	if sc == nil {
		return ""
	}
	if sc.AllowPrivilegeEscalation != nil && !*sc.AllowPrivilegeEscalation {
		if sc.Privileged != nil && *sc.Privileged {
			return "securityContext: Invalid value: cannot set `allowPrivilegeEscalation` to false and `privileged` to true"
		}
		if sc.Capabilities != nil && slices.Contains(sc.Capabilities.Add, "CAP_SYS_ADMIN") {
			return "securityContext: Invalid value: cannot set `allowPrivilegeEscalation` to false and `capabilities.Add` CAP_SYS_ADMIN"
		}
	}
	if p := sc.SeccompProfile; p != nil && p.Type != "RuntimeDefault" && p.Type != "Unconfined" {
		return "securityContext.seccompProfile.type: Unsupported value: \"" + p.Type + "\""
	}
	p := sc.AppArmorProfile
	if p == nil {
		return ""
	}
	var matching string
	switch p.Type {
	case "Localhost":
		if p.LocalhostProfile == "" {
			return "securityContext.appArmorProfile.localhostProfile: Required value: must be set when AppArmor type is Localhost"
		}
		matching = "localhost/" + p.LocalhostProfile
	case "RuntimeDefault", "Unconfined":
		if p.LocalhostProfile != "" {
			return "securityContext.appArmorProfile.localhostProfile: Invalid value: can only be set when AppArmor type is Localhost"
		}
		matching = map[string]string{"RuntimeDefault": "runtime/default", "Unconfined": "unconfined"}[p.Type]
	default:
		return "securityContext.appArmorProfile.type: Unsupported value: \"" + p.Type + "\""
	}
	if annotation != "" && annotation != matching {
		return "securityContext.appArmorProfile.type: Forbidden: apparmor type in annotation and field must match"
	}
	return ""
}
