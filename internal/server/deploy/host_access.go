package deploy

import (
	"path"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// HostAccess is one item of a deployment's own container options that takes
// host access or bypasses the container's isolation (ADR 0129): a docker arg
// of the closed set in decision 2, an extra mount of a protected host
// directory (decision 3), or an environment key a vendor's runtime reads to
// hand over host devices or change host state (decision 8). Whether it is
// refused is not decided here: that takes the platform setting and, on an
// edit, the stored deployment (deployment.Service.ContainerHostAccess).
type HostAccess struct {
	// Index is the docker arg's index in docker_args, or the mount row's in
	// extra_mounts.
	Index int
	// Arg and Option name a docker arg item: the token as written and the
	// option it states.
	Arg    string
	Option string
	// Value is the option's value as written, wherever the args state it.
	Value string
	// HostPath and Protected name a mount item: the row's host path as
	// written and the protected directory it hits.
	HostPath  string
	Protected string
	// Volume names a named volume item, which only TenantHostAccess lists.
	Volume string
	// EnvKey names an environment item. Owned: the key is the platform's
	// own, refused whatever the setting says (decision 8, tier one).
	EnvKey string
	Owned  bool
	// managed: the item is listed only because the platform sets the option
	// itself (managedDockerOptions).
	managed bool
	key     string
}

// Key is the item's meaning: the option and its normalized value, or the
// mount's cleaned host path. Two spellings of the same thing have one key.
func (h HostAccess) Key() string { return h.key }

// Refusal is the coded error that refuses the item.
func (h HostAccess) Refusal() error {
	if h.Owned {
		return messages.NewProductError(messages.ErrorEnvPlatformOwnedRefused,
			"env "+h.EnvKey+" is the platform's own: the container runtime would change the host or what it mounts; remove it",
			map[string]any{"key": h.EnvKey})
	}
	if h.EnvKey != "" {
		return messages.NewProductError(messages.ErrorEnvHostAccessRefused,
			"env "+h.EnvKey+" hands host devices to the container; a platform administrator can allow host access in the security settings",
			map[string]any{"key": h.EnvKey})
	}
	if h.HostPath != "" {
		return messages.NewProductError(messages.ErrorMountHostPathHostAccessRefused,
			"mount host path "+h.HostPath+" gives the container the host's "+h.Protected+"; a platform administrator can allow host access in the security settings",
			map[string]any{"host_path": h.HostPath, "protected": h.Protected})
	}
	return messages.NewProductError(messages.ErrorDockerArgHostAccessRefused,
		"docker arg "+h.Arg+" gives the container host access ("+h.Option+"); a platform administrator can allow host access in the security settings",
		map[string]any{"arg": h.Arg, "option": h.Option})
}

// Warning is the warning that names the item where it is accepted.
func (h HostAccess) Warning() messages.Warning {
	if h.Owned {
		return messages.NewWarning(messages.WarningEnvPlatformOwned, map[string]any{"key": h.EnvKey})
	}
	if h.EnvKey != "" {
		return messages.NewWarning(messages.WarningEnvHostAccess, map[string]any{"key": h.EnvKey})
	}
	if h.HostPath != "" {
		return messages.NewWarning(messages.WarningMountHostPathHostAccess, map[string]any{"host_path": h.HostPath, "protected": h.Protected})
	}
	return messages.NewWarning(messages.WarningDockerArgHostAccess, map[string]any{"arg": h.Arg, "option": h.Option})
}

// HostAccess lists the overrides' host access items: the docker args', the
// mounts', then the environment's.
func (o ContainerOverrides) HostAccess() []HostAccess {
	items := append(DockerArgHostAccess(o.DockerArgs), MountHostAccess(o.ExtraMounts)...)
	return append(items, EnvHostAccess(o.Env)...)
}

// HostAccessWarnings names each item as accepted.
func HostAccessWarnings(items []HostAccess) []messages.Warning {
	var warnings []messages.Warning
	for _, item := range items {
		warnings = append(warnings, item.Warning())
	}
	return warnings
}

// defaultCapabilities is docker's default capability set, which is what the
// Pod Security Standards Baseline allows a container to add.
var defaultCapabilities = []string{
	"AUDIT_WRITE", "CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "MKNOD",
	"NET_BIND_SERVICE", "SETFCAP", "SETGID", "SETPCAP", "SETUID", "SYS_CHROOT",
}

// safeSysctls are the sysctls the Baseline allows.
var safeSysctls = []string{
	"kernel.shm_rmid_forced", "net.ipv4.ip_local_port_range", "net.ipv4.ip_unprivileged_port_start",
	"net.ipv4.tcp_syncookies", "net.ipv4.ping_group_range", "net.ipv4.ip_local_reserved_ports",
	"net.ipv4.tcp_keepalive_time", "net.ipv4.tcp_fin_timeout", "net.ipv4.tcp_keepalive_intvl",
	"net.ipv4.tcp_keepalive_probes",
}

// hostAccessValue answers whether the option at args[index], whose value is
// value, takes host access, and the normalized value its key carries. Every
// option of ADR 0129 decision 2 has a case, docker's (--use-api-socket mounts
// the node's API socket and registry credentials) and the ones only
// nerdctl has (--pidfile, --rootfs, --init-binary, a binary:// log driver,
// a json-file log-path); any other option is not host access. The options the
// Kubernetes runtime driver translates (--pid, --ipc, --cap-add, --device)
// are read without the quotes around their value, as that driver reads them.
func hostAccessValue(option, value string) (string, bool) {
	unquoted := strings.Trim(value, `"'`)
	switch option {
	case "--privileged", "--rootfs", "--use-api-socket":
		return "", !strings.EqualFold(value, "false")
	case "--pid":
		return strings.ToLower(unquoted), value != ""
	case "--ipc":
		lower := strings.ToLower(unquoted)
		return lower, lower == "host" || strings.HasPrefix(lower, "container:")
	case "--uts", "--userns", "--cgroupns":
		lower := strings.ToLower(value)
		return lower, lower == "host"
	case "--cap-add":
		var refused []string
		for _, capability := range strings.Split(unquoted, ",") {
			name := strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(capability)), "CAP_")
			if name != "" && !slices.Contains(defaultCapabilities, name) {
				refused = append(refused, name)
			}
		}
		slices.Sort(refused)
		return strings.Join(refused, ","), len(refused) > 0
	case "--security-opt":
		normalized := strings.ToLower(value)
		if !strings.Contains(normalized, "=") {
			normalized = strings.Replace(normalized, ":", "=", 1)
		}
		return normalized, normalized != "no-new-privileges" && normalized != "no-new-privileges=true"
	case "--sysctl":
		name, _, _ := strings.Cut(value, "=")
		return value, !slices.Contains(safeSysctls, strings.TrimSpace(name))
	case "--log-driver":
		lower := strings.ToLower(value)
		return lower, strings.HasPrefix(lower, "binary://")
	case "--log-opt":
		key, _, _ := strings.Cut(value, "=")
		return value, strings.EqualFold(strings.TrimSpace(key), "log-path")
	case "--device":
		return unquoted, value != ""
	case "--device-cgroup-rule", "--volumes-from", "--cgroup-parent", "--cidfile", "--label-file",
		"--pidfile", "--init-binary":
		return value, value != ""
	case "--annotation", "--label":
		key, rest, _ := strings.Cut(value, "=")
		key = strings.ToLower(strings.TrimSpace(key))
		return key + "=" + rest, CDIAnnotationKey(key)
	}
	return "", false
}

// CDIAnnotationKey answers whether an OCI annotation key asks the runtime
// for devices by CDI name: its prefix, up to the first "/", ends with
// cdi.k8s.io (cdi.k8s.io/<name>, nvidia.cdi.k8s.io/<name>), whatever the
// case. The NVIDIA runtime and containerd's CRI read cdi.k8s.io/ keys, and
// one such key hands the container every GPU on the node (ADR 0129
// decision 2). Other annotations do not ask for devices.
func CDIAnnotationKey(key string) bool {
	prefix, _, named := strings.Cut(strings.ToLower(strings.TrimSpace(key)), "/")
	return named && strings.HasSuffix(prefix, "cdi.k8s.io")
}

// shortLabelValue reads nerdctl's and docker's -l, the short spelling of
// --label, in a token such as "-l", "-lkey=value" or "-it -l": nerdctl hands
// a container's labels to the runtime as OCI annotations, so a label is an
// annotation there. inline reports a value written in the token itself.
func shortLabelValue(token string) (value string, inline, label bool) {
	if strings.HasPrefix(token, "--") || !strings.HasPrefix(token, "-") {
		return "", false, false
	}
	for i := 1; i < len(token); i++ {
		letter := token[i]
		if letter == 'l' {
			value = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(token[i+1:]), "="))
			return value, value != "", true
		}
		if strings.IndexByte(shortValueOptions, letter) >= 0 || letter == ' ' || letter == '=' {
			return "", false, false
		}
	}
	return "", false, false
}

// DockerArgHostAccess lists the docker args of the closed set in ADR 0129
// decision 2, in argument order. It judges the arguments the launch runs
// (launchedDockerArgs); an item names the row its option is written in, and a
// row with two such options is two items. --privileged, --rootfs and
// --use-api-socket are flags and only read a value after "=". An annotation,
// or a label (which nerdctl passes on as one), is in the set when its key
// asks for CDI devices.
func DockerArgHostAccess(args []string) []HostAccess {
	var items []HostAccess
	launched := launchedDockerArgs(args)
	for index, arg := range launched {
		option := dockerOptionName(arg.option())
		value, next := launchedOptionValue(launched, index)
		if option == "" {
			short, inline, label := shortLabelValue(arg.option())
			if !label {
				continue
			}
			option = "--label"
			if inline {
				value = short
			}
		}
		if next && flagDockerOptions[option] {
			value = ""
		}
		normalized, hostAccess := hostAccessValue(option, value)
		if !hostAccess {
			continue
		}
		items = append(items, HostAccess{Index: arg.row, Arg: strings.TrimSpace(args[arg.row]), Option: option, Value: value, key: option + "=" + normalized})
	}
	return items
}

// writtenOptionValue answers the value a token carries itself: everything
// after the first "=" or space that follows the option name, so a row such as
// "--security-opt no-new-privileges=true" reads as docker would read the two
// arguments it is split into (launchedDockerArgs).
func writtenOptionValue(token string) (string, bool) {
	at := strings.IndexAny(token, " =")
	if at < 0 {
		return "", false
	}
	return strings.TrimSpace(token[at+1:]), true
}

// protectedHostDirectories are the host directories of ADR 0129 decision 3.
// A parent of several answers the first listed.
var protectedHostDirectories = []string{
	"/etc", "/root", "/boot", "/proc", "/sys", "/dev", "/run", "/var/lib", "/var/run",
	"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32", "/opt/gpuworks",
}

// agentModelsDirectory is the default model directory inside the agent's
// state directory: mounting it is not host access.
const agentModelsDirectory = "/opt/gpuworks/models"

// MountHostAccess lists the mount rows whose host path, cleaned as written
// (symlinks on the node are not resolved), equals, lies inside or is a parent
// of a protected directory.
func MountHostAccess(mounts []ContainerMount) []HostAccess {
	var items []HostAccess
	for index, mount := range mounts {
		written := strings.TrimSpace(mount.HostPath)
		if !strings.HasPrefix(written, "/") {
			continue
		}
		if protected := protectedDirectoryOf(path.Clean(written)); protected != "" {
			items = append(items, HostAccess{Index: index, HostPath: mount.HostPath, Protected: protected, key: "mount:" + path.Clean(written)})
		}
	}
	return items
}

func protectedDirectoryOf(clean string) string {
	if clean == agentModelsDirectory || strings.HasPrefix(clean, agentModelsDirectory+"/") {
		return ""
	}
	for _, protected := range protectedHostDirectories {
		if clean == protected || strings.HasPrefix(clean, protected+"/") || strings.HasPrefix(protected, strings.TrimSuffix(clean, "/")+"/") {
			return protected
		}
	}
	return ""
}
