package deploy

import (
	"errors"
	"regexp"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// TenantHostAccess lists what a deployment outside the default tenant may
// not state in its own container options, whatever the platform setting
// container_host_access says (ADR 0129 decision 9): every item of
// HostAccess, every docker arg that is not in tenantDockerOptions or names a
// path of the node, every mount row with a host path, and every named volume,
// which the container runtime shares by name among all containers of a node.
// A mount row naming a registered model is none of these: the platform finds
// its directory.
func (o ContainerOverrides) TenantHostAccess() []HostAccess {
	// DockerArgErrors refuses the options the platform manages, by codes that
	// name the field to use.
	items := slices.DeleteFunc(uncontainedDockerArgs(o.DockerArgs), func(item HostAccess) bool { return item.managed })
	for index, mount := range o.ExtraMounts {
		switch {
		case mount.Volume != "":
			items = append(items, HostAccess{Index: index, Volume: mount.Volume, key: "volume:" + mount.Volume})
		case strings.TrimSpace(mount.HostPath) != "":
			items = append(items, HostAccess{Index: index, HostPath: mount.HostPath, key: "mount:" + mount.HostPath})
		}
	}
	return append(items, EnvHostAccess(o.Env)...)
}

// uncontainedDockerArgs lists the docker args that are not known to stay
// inside the container, in argument order: every item of DockerArgHostAccess,
// every option that tenantDockerOptions does not have, the ones the platform
// manages included, one whose value names a path of the node, and an argument
// that is no option. Outside the default tenant they are refused
// (TenantHostAccess). A market launch lists more (LaunchRiskDockerArgs).
func uncontainedDockerArgs(rows []string) []HostAccess {
	return listDockerArgs(rows, func(string, string) bool { return false })
}

// listDockerArgs lists the items of DockerArgHostAccess and unlistedDockerArgs
// in argument order. extra answers whether an option of tenantDockerOptions is
// listed for its value too.
func listDockerArgs(rows []string, extra func(option, value string) bool) []HostAccess {
	items := DockerArgHostAccess(rows)
	for _, item := range unlistedDockerArgs(rows, extra) {
		if !slices.ContainsFunc(items, func(listed HostAccess) bool { return listed.Index == item.Index && listed.Option == item.Option }) {
			items = append(items, item)
		}
	}
	slices.SortStableFunc(items, func(a, b HostAccess) int { return a.Index - b.Index })
	return items
}

// TenantRefusal is the coded error that refuses an item of TenantHostAccess.
// Unlike Refusal it points at no setting: none allows the item.
func (h HostAccess) TenantRefusal() error {
	const rule = ", which only deployments of the default tenant may do"
	switch {
	case h.Owned:
		return h.Refusal()
	case h.EnvKey != "":
		return messages.NewProductError(messages.ErrorEnvHostAccessTenantRefused,
			"env "+h.EnvKey+" hands host devices to the container"+rule, map[string]any{"key": h.EnvKey})
	case h.Volume != "":
		return messages.NewProductError(messages.ErrorMountVolumeTenantRefused,
			"mount volume "+h.Volume+" is shared by name with the node's other containers"+rule, map[string]any{"volume": h.Volume})
	case h.HostPath != "":
		return messages.NewProductError(messages.ErrorMountHostPathTenantRefused,
			"mount host path "+h.HostPath+" gives the container a directory of the node"+rule, map[string]any{"host_path": h.HostPath})
	}
	return messages.NewProductError(messages.ErrorDockerArgHostAccessTenantRefused,
		"docker arg "+h.Arg+" ("+h.Option+") uses the node or is not an option known to stay inside the container"+rule, map[string]any{"arg": h.Arg, "option": h.Option})
}

// TenantDockerArgError is an error of ValidateDockerArgs or DockerArgErrors as
// a deployment outside the default tenant reads it: an argument that is no
// option, and an option without its value that TenantHostAccess lists too, are
// refused by the code of TenantHostAccess. Other errors are unchanged.
func TenantDockerArgError(err error) error {
	var refusal *messages.ProductError
	if !errors.As(err, &refusal) {
		return err
	}
	arg, _ := refusal.Params()["arg"].(string)
	switch refusal.Code() {
	case ErrorDockerArgNotAnOption:
		argument, _ := refusal.Params()["argument"].(string)
		return HostAccess{Arg: arg, Option: argument}.TenantRefusal()
	case ErrorDockerArgValueMissing:
		option, _ := refusal.Params()["option"].(string)
		if len(ContainerOverrides{DockerArgs: []string{option}}.TenantHostAccess()) > 0 {
			return HostAccess{Arg: arg, Option: option}.TenantRefusal()
		}
	}
	return err
}

// tenantDockerOption says how an option of tenantDockerOptions reads.
type tenantDockerOption int

const (
	// tenantFlag takes no value from the next argument.
	tenantFlag tenantDockerOption = iota + 1
	// tenantValue takes a value, which may not name a path of the node.
	tenantValue
	// tenantContainerPath takes a path or a command inside the container.
	tenantContainerPath
)

// tenantDockerOptions are the docker run and nerdctl run options a deployment
// outside the default tenant may state; an option missing here is refused, so
// one a later docker or nerdctl adds is too. The list says only that an option
// stays away from the node; harmlessLaunchOptions says which of them are no
// risk in a market launch. Options of ADR 0129 decision 2 that have harmless
// values are listed, and hostAccessValue judges the value.
//
// Left out on purpose, beside what names the node outright: --link and
// --volume-driver, which reach another container and a plugin of the node;
// --privileged, --ulimit and --security-opt in every form, whose effect
// depends on the runtime of the node the deployment is placed on.
var tenantDockerOptions = func() map[string]tenantDockerOption {
	options := map[string]tenantDockerOption{
		"--workdir": tenantContainerPath, "--tmpfs": tenantContainerPath, "--health-cmd": tenantContainerPath,
	}
	for _, flag := range []string{
		"--init", "--interactive", "--tty", "--quiet", "--read-only", "--no-healthcheck", "--oom-kill-disable",
		"--sig-proxy", "--disable-content-trust",
	} {
		options[flag] = tenantFlag
	}
	for _, option := range []string{
		"--add-host", "--annotation", "--blkio-weight", "--cap-add", "--cap-drop", "--cgroupns", "--cpu-rt-period",
		"--cpu-rt-runtime", "--cpu-shares", "--cpuset-cpus", "--cpuset-mems", "--detach-keys", "--dns", "--dns-opt",
		"--dns-option", "--dns-search", "--domainname", "--expose", "--group-add", "--health-interval",
		"--health-retries", "--health-start-interval", "--health-start-period", "--health-timeout", "--hostname",
		"--ip", "--ip6", "--ipc", "--kernel-memory", "--label", "--link-local-ip", "--log-driver", "--log-opt",
		"--mac-address", "--memory-swappiness", "--network-alias", "--oom-score-adj", "--pids-limit", "--platform",
		"--pull", "--stop-signal", "--stop-timeout", "--storage-opt", "--sysctl", "--user", "--userns", "--uts",
	} {
		options[option] = tenantValue
	}
	return options
}()

// tenantLogOptions are the --log-opt keys such a deployment may state. The
// others name a file the node's daemon opens, whatever the path looks like,
// or use the node's own cloud credentials.
var tenantLogOptions = []string{
	"max-size", "max-file", "compress", "mode", "max-buffer-size", "tag", "labels", "labels-regex", "env", "env-regex",
	"syslog-address", "syslog-facility", "syslog-format", "syslog-tls-skip-verify",
	"gelf-address", "gelf-compression-type", "gelf-compression-level", "gelf-tcp-max-reconnect", "gelf-tcp-reconnect-delay",
	"fluentd-address", "fluentd-async", "fluentd-buffer-limit", "fluentd-max-retries", "fluentd-request-ack",
	"fluentd-retry-wait", "fluentd-sub-second-precision",
	"splunk-token", "splunk-url", "splunk-source", "splunk-sourcetype", "splunk-index", "splunk-caname",
	"splunk-insecureskipverify", "splunk-format", "splunk-verify-connection", "splunk-gzip", "splunk-gzip-level",
}

// shortDockerOptions spells out the short options of docker run and nerdctl,
// shortDockerFlags those that take no value.
var (
	shortDockerOptions = map[byte]string{
		'c': "--cpu-shares", 'h': "--hostname", 'l': "--label", 'u': "--user", 'w': "--workdir", 'H': "--host", 'n': "--namespace",
	}
	shortDockerFlags = map[byte]string{'i': "--interactive", 't': "--tty", 'q': "--quiet"}
)

var (
	// networkURL is a URL that leads to a network address, not to a file or
	// socket of the node.
	networkURL = regexp.MustCompile(`(?i)\b(https?|tcp|udp|tls|tcp\+tls|grpc)://[^\s,"']*`)
	// pathStart is where an absolute or explicitly relative path begins: at
	// the start of a value or after a separator.
	pathStart = regexp.MustCompile(`(^|[\s,;|=:"'\[{(])(\.{0,2}|~)/`)
)

// unlistedDockerArgs lists the docker args that are not known to be harmless
// beside the closed set: an option tenantDockerOptions does not have, one
// whose value names a path of the node, and an argument that is neither an
// option nor the value of one. A label or an annotation counts: the runtime
// reads them. An option the platform manages is marked as such, unless its
// value names such a path. An option extra answers true for is listed too.
func unlistedDockerArgs(rows []string, extra func(option, value string) bool) []HostAccess {
	var items []HostAccess
	launched := launchedDockerArgs(rows)
	for index := 0; index < len(launched); index++ {
		row, token := launched[index].row, strings.TrimSpace(launched[index].text)
		if !strings.HasPrefix(token, "-") {
			if token != "" {
				items = append(items, HostAccess{Index: row, Arg: strings.TrimSpace(rows[row]), Option: token, key: token})
			}
			continue
		}
		option, value, inline := dockerArgOption(token)
		kind := tenantDockerOptions[option]
		if !inline && index+1 < len(launched) {
			next := strings.TrimSpace(launched[index+1].text)
			switch {
			case kind == tenantValue || kind == tenantContainerPath:
				// Docker reads the next argument as the value, a leading
				// "-" included (--oom-score-adj -500).
				value = next
				index++
			case kind != tenantFlag && !strings.HasPrefix(next, "-"):
				value = next
				index++
			}
		}
		_, managed := managedDockerOptions[dockerOptionName(token)]
		reaches := kind != tenantContainerPath && namesHost(option, value)
		if kind == 0 || reaches || extra(option, value) {
			items = append(items, HostAccess{Index: row, Arg: strings.TrimSpace(rows[row]), Option: option, Value: value, managed: managed && !reaches, key: option + "=" + value})
		}
	}
	// The agent takes some of the platform's options out of the arguments by
	// their text, also where docker would read a value (agentReadDockerOptions),
	// and the arguments behind them then read differently.
	for _, arg := range launched {
		option := dockerOptionName(arg.option())
		if _, managed := managedDockerOptions[option]; managed && arg.value {
			value, _ := writtenOptionValue(strings.TrimSpace(arg.text))
			items = append(items, HostAccess{Index: arg.row, Arg: strings.TrimSpace(rows[arg.row]), Option: option, Value: value, managed: true, key: option + "=" + value})
		}
	}
	return items
}

// namesHost answers whether an option's value names something of the node.
func namesHost(option, value string) bool {
	switch option {
	case "--log-driver":
		if strings.Contains(value, "://") {
			return true
		}
	case "--log-opt":
		key, _, _ := strings.Cut(value, "=")
		if value != "" && !slices.Contains(tenantLogOptions, strings.TrimSpace(key)) {
			return true
		}
	}
	return pathStart.MatchString(networkURL.ReplaceAllString(value, ""))
}

// dockerArgOption is the option a token names and the value the token carries
// itself; inline is false when it carries none. In a combined short token the
// first letter that is no flag names the option.
func dockerArgOption(token string) (option, value string, inline bool) {
	if strings.HasPrefix(token, "--") {
		value, inline = writtenOptionValue(token)
		if at := strings.IndexAny(token, " ="); at >= 0 {
			token = token[:at]
		}
		return token, value, inline
	}
	for i := 1; i < len(token); i++ {
		letter := token[i]
		if flag, ok := shortDockerFlags[letter]; ok {
			option = flag
			if i+1 < len(token) && token[i+1] == '=' {
				return option, token[i+2:], true
			}
			continue
		}
		option = "-" + string(letter)
		if long, ok := shortDockerOptions[letter]; ok {
			option = long
		}
		rest := token[i+1:]
		return option, strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(rest), "=")), rest != ""
	}
	if option == "" {
		option = token
	}
	return option, "", false
}
