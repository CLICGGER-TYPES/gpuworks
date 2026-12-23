package kube

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/agent/runtime/kube/kubeapi"
)

// The docker options about limits and confinement, --ulimit and
// --security-opt, become the narrowest pod setting that gives what they ask
// for; none of them makes the pod privileged. What a pod cannot state is left
// out and listed in dockerTranslation.Unstated, which Run logs: a deployment
// that carries it still starts, with the node's own limits and the pod's
// default confinement.

// appArmorAnnotation is how a cluster older than Kubernetes 1.30, which has
// no appArmorProfile field and drops it, reads the profile of the container
// ContainerName. The API server of a newer one takes both when they agree.
const appArmorAnnotation = "container.apparmor.security.beta.kubernetes.io/" + ContainerName

const (
	// ipcLock lifts the locked-memory limit: the kernel does not count what a
	// process with it locks, registers with an RDMA device or hands to
	// io_uring.
	ipcLock = "IPC_LOCK"
	// memlockFloor is the locked memory, in bytes, every node lets a process
	// have (the kernel's old default; newer ones allow 8 MiB). A limit up to
	// it needs no capability.
	memlockFloor = 64 << 10
	// selinuxUnconfined is the SELinux type of containers that run without
	// SELinux separation, as docker's label=disable runs them.
	selinuxUnconfined = "spc_t"
)

// confinement is what --security-opt options ask of the pod's container.
type confinement struct {
	NoNewPrivileges bool
	Seccomp         *kubeapi.SeccompProfile
	AppArmor        *kubeapi.AppArmorProfile
	SELinux         kubeapi.SELinuxOptions
	selinuxDisabled bool
}

// addUlimit translates an --ulimit value, NAME=SOFT[:HARD]. A pod has no
// ulimits: its container runs with the ones the node's container runtime has.
// Of memlock the last one counts, as in docker (stateMemlock).
func (t *dockerTranslation) addUlimit(value string) {
	name, limits, _ := strings.Cut(value, "=")
	if name == "memlock" {
		if limit, ok := highestLimit(limits); ok {
			if t.memlock = &limit; limit < 0 {
				return
			}
		}
	}
	t.Unstated = append(t.Unstated, "--ulimit="+value)
}

// stateMemlock turns a memlock limit above what every node allows into
// IPC_LOCK, also a finite one, which a pod cannot state and which the node's
// own limit may be below.
func (t *dockerTranslation) stateMemlock() {
	if t.memlock != nil && (*t.memlock < 0 || *t.memlock > memlockFloor) {
		t.addCapability(ipcLock)
	}
}

// highestLimit is the most a process under SOFT[:HARD] can have, -1 for no
// limit; ok is false when docker would not read it.
func highestLimit(limits string) (limit int64, ok bool) {
	soft, hard, both := strings.Cut(limits, ":")
	limit, err := strconv.ParseInt(soft, 10, 64)
	if err == nil && both {
		limit, err = strconv.ParseInt(hard, 10, 64)
	}
	return limit, err == nil
}

// settle decides what depends on the node: a device the plugin does not hand
// out makes the pod privileged, a named AppArmor profile the node does not
// enforce is left out, because the pod would not start with it, and
// no-new-privileges is left out where Kubernetes refuses it.
func (t *dockerTranslation) settle(o podOptions) {
	if len(t.Devices) > 0 && o.UncoveredDevices {
		t.Privileged = true
	}
	if p := t.AppArmor; p != nil && p.Type == "Localhost" && (o.AppArmorLoaded == nil || !o.AppArmorLoaded(p.LocalhostProfile)) {
		t.AppArmor = nil
		t.Unstated = append(t.Unstated, "--security-opt=apparmor="+p.LocalhostProfile)
	}
	if t.NoNewPrivileges && t.gainsPrivileges() {
		t.Unstated = append(t.Unstated, "--security-opt=no-new-privileges")
	}
}

func (t *dockerTranslation) addCapability(name string) {
	if !slices.Contains(t.CapAdd, name) {
		t.CapAdd = append(t.CapAdd, name)
	}
}

// addSecurityOpt translates a --security-opt value, read as docker reads it:
// KEY=VALUE, or KEY:VALUE where it has no "=".
func (t *dockerTranslation) addSecurityOpt(option string) {
	key, value, hasValue := strings.Cut(option, "=")
	if !hasValue {
		key, value, hasValue = strings.Cut(option, ":")
	}
	stated := false
	switch key {
	case "no-new-privileges":
		on, err := strconv.ParseBool(value)
		if stated = err == nil || !hasValue; stated {
			t.NoNewPrivileges = on || !hasValue
		}
	case "seccomp":
		// A profile file is on the node where docker reads it; a pod names one
		// only below the kubelet's own directory. Without a filter the
		// container keeps every call the profile may allow.
		stated = value == "unconfined" || value == "builtin"
		t.Seccomp = &kubeapi.SeccompProfile{Type: "Unconfined"}
		if value == "builtin" {
			t.Seccomp.Type = "RuntimeDefault"
		}
	case "apparmor":
		stated = value != ""
		switch value {
		case "":
		case "unconfined":
			t.AppArmor = &kubeapi.AppArmorProfile{Type: "Unconfined"}
		case "docker-default", "nerdctl-default":
			// The container runtime's own profile, which a pod has when it
			// names none; naming it would keep the pod off a node without
			// AppArmor.
			t.AppArmor = nil
		default:
			t.AppArmor = &kubeapi.AppArmorProfile{Type: "Localhost", LocalhostProfile: value}
		}
	case "label":
		stated = t.addSELinuxLabel(value)
	case "disable": // docker's old spelling of label=disable
		stated = !hasValue && t.addSELinuxLabel("disable")
	}
	if !stated {
		t.Unstated = append(t.Unstated, "--security-opt="+option)
	}
}

// addSELinuxLabel translates the value of a label option and answers whether
// a pod can state it.
func (t *dockerTranslation) addSELinuxLabel(label string) bool {
	if label == "disable" {
		t.selinuxDisabled = true
		return true
	}
	name, value, _ := strings.Cut(label, ":")
	fields := map[string]*string{"user": &t.SELinux.User, "role": &t.SELinux.Role, "type": &t.SELinux.Type, "level": &t.SELinux.Level}
	field := fields[name]
	if field == nil || value == "" {
		return false
	}
	*field = value
	return true
}

// securityContext is the container's security context, nil when the workload
// asks for none.
func (t *dockerTranslation) securityContext() *kubeapi.SecurityContext {
	sc := &kubeapi.SecurityContext{SeccompProfile: t.Seccomp, AppArmorProfile: t.AppArmor}
	if t.Privileged {
		yes := true
		sc.Privileged = &yes
	}
	if len(t.CapAdd) > 0 {
		sc.Capabilities = &kubeapi.Capabilities{Add: t.CapAdd}
	}
	switch {
	case t.selinuxDisabled:
		sc.SELinuxOptions = &kubeapi.SELinuxOptions{Type: selinuxUnconfined}
	case t.SELinux != (kubeapi.SELinuxOptions{}):
		options := t.SELinux
		sc.SELinuxOptions = &options
	}
	if t.NoNewPrivileges && !t.gainsPrivileges() {
		no := false
		sc.AllowPrivilegeEscalation = &no
	}
	if *sc == (kubeapi.SecurityContext{}) {
		return nil
	}
	return sc
}

// gainsPrivileges answers whether the container is one Kubernetes refuses to
// create with allowPrivilegeEscalation false.
func (t *dockerTranslation) gainsPrivileges() bool {
	return t.Privileged || slices.Contains(t.CapAdd, "SYS_ADMIN") || slices.Contains(t.CapAdd, "ALL")
}

// appArmorLoaded answers whether the node whose file system is at root
// enforces the AppArmor profile name, checked as containerd checks it before
// it starts a container with one: AppArmor is on, its parser is installed and
// the kernel lists the profile. What cannot be read counts as no.
func appArmorLoaded(root, name string) bool {
	enabled, err := os.ReadFile(filepath.Join(root, "/sys/module/apparmor/parameters/enabled"))
	if err != nil || !strings.HasPrefix(string(enabled), "Y") {
		return false
	}
	if _, err := os.Stat(filepath.Join(root, "/sbin/apparmor_parser")); err != nil {
		return false
	}
	profiles, err := os.ReadFile(filepath.Join(root, "/sys/kernel/security/apparmor/profiles"))
	if err != nil {
		return false
	}
	return slices.ContainsFunc(strings.Split(string(profiles), "\n"), func(line string) bool {
		return strings.HasPrefix(line, name+" (")
	})
}

// appArmorAnnotationValue is AppArmor as appArmorAnnotation spells it.
func appArmorAnnotationValue(p kubeapi.AppArmorProfile) string {
	if p.Type == "Localhost" {
		return "localhost/" + p.LocalhostProfile
	}
	return "unconfined"
}
