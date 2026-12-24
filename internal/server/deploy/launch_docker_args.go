package deploy

import (
	"regexp"
	"slices"
	"strings"
)

// LaunchRiskDockerArgs lists the docker args of a market release, or of a
// deployment of one, that are not known to be harmless, in argument order: a
// risk to accept each (officialspec.LaunchRisks). Staying away from the node,
// which is all uncontainedDockerArgs asks, is not enough here. The option may
// also not run a program, decide which code the engine loads, change where a
// name leads or send the container's output elsewhere, so an option is
// harmless only when harmlessLaunchOptions has it too.
func LaunchRiskDockerArgs(rows []string) []HostAccess {
	return listDockerArgs(rows, func(option, value string) bool {
		harmless, listed := harmlessLaunchOptions[option]
		return !listed || harmless != nil && !harmless(value)
	})
}

// harmlessLaunchOptions are the options of tenantDockerOptions that are no
// risk in a market launch either, with the values for which that holds; nil
// is every value uncontainedDockerArgs does not list. An option added to
// tenantDockerOptions is a risk until it is judged here.
//
// Left out on purpose:
//   - --health-cmd runs its value in the container, again and again;
//   - --workdir is where relative paths lead, and Python started with -m
//     loads modules from it before the installed ones;
//   - --add-host, --dns, --dns-opt, --dns-option, --dns-search, --domainname
//     and --network-alias decide which address a name leads to, and with it
//     where a download comes from;
//   - --annotation has no reader but the container runtime;
//   - --user and --sysctl, which the signed rules list whatever the value.
var harmlessLaunchOptions = func() map[string]func(value string) bool {
	options := map[string]func(string) bool{
		"--label": plainLabel.MatchString,
		// The other drivers can send the log over the network.
		"--log-driver": func(value string) bool {
			return slices.Contains([]string{"json-file", "local", "journald", "none"}, value)
		},
		// The other keys name an address, a credential or a certificate.
		"--log-opt": func(value string) bool {
			key, _, _ := strings.Cut(value, "=")
			return slices.Contains([]string{
				"max-size", "max-file", "compress", "mode", "max-buffer-size", "tag", "labels", "labels-regex", "env", "env-regex",
			}, strings.TrimSpace(key))
		},
	}
	for _, option := range []string{
		"--init", "--interactive", "--tty", "--quiet", "--read-only", "--no-healthcheck", "--oom-kill-disable",
		"--sig-proxy", "--disable-content-trust", "--tmpfs", "--blkio-weight", "--cap-add", "--cap-drop", "--cgroupns",
		"--cpu-rt-period", "--cpu-rt-runtime", "--cpu-shares", "--cpuset-cpus", "--cpuset-mems", "--detach-keys",
		"--expose", "--group-add", "--health-interval", "--health-retries", "--health-start-interval",
		"--health-start-period", "--health-timeout", "--hostname", "--ip", "--ip6", "--ipc", "--kernel-memory",
		"--link-local-ip", "--mac-address", "--memory-swappiness", "--oom-score-adj", "--pids-limit", "--platform",
		"--pull", "--stop-signal", "--stop-timeout", "--storage-opt", "--userns", "--uts",
	} {
		options[option] = nil
	}
	return options
}()

// plainLabel is a label whose key has no namespace. A key with one, such as
// run.oci.handler, is addressed to a program that reads it, and nerdctl hands
// labels to the container runtime as annotations.
var plainLabel = regexp.MustCompile(`^[A-Za-z0-9_-]+(=|$)`)
