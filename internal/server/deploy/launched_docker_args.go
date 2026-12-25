package deploy

import (
	"slices"
	"strings"
)

// launchedDockerArg is one argument of the docker run the launch makes, with
// where it was written. The rows of docker_args are not what docker reads:
// "--init --privileged" is one row and two options, so every check of docker
// args judges these and names the row.
type launchedDockerArg struct {
	// text is the argument as docker reads it.
	text string
	// row is the index of the row it comes from.
	row int
	// inner: the argument is the second half of its row, not its beginning.
	inner bool
	// value: docker can only read the argument as the value of the option
	// before it, never as an option.
	value bool
	// maybeValue: docker may read the argument as that value, because the
	// option before it is one not known here.
	maybeValue bool
}

// option is the argument as a check reads it: trimmed, or "" for an inner
// argument that is certainly a value, such as the "-500" of
// "--oom-score-adj -500". An argument that begins a row is judged as an
// option even after one that takes a value, and so is one the agent reads as
// an option wherever it stands (agentReadDockerOptions).
func (a launchedDockerArg) option() string {
	text := strings.TrimSpace(a.text)
	if a.inner && a.value {
		if name, _, _ := strings.Cut(text, "="); !slices.Contains(agentReadDockerOptions, name) {
			return ""
		}
	}
	return text
}

// notAnOption answers whether the argument is neither an option nor the value
// of the one before it; "--" is no option. After an option not known here the argument may be that
// option's value and is not reported, but the one behind it is. "--" is
// reported there too: an option that really takes it as a value can be written
// with "=".
func (a launchedDockerArg) notAnOption() bool {
	text := strings.TrimSpace(a.text)
	if a.value {
		return false
	}
	return text == "--" || (!a.maybeValue && (text == "-" || !strings.HasPrefix(text, "-")))
}

// agentReadDockerOptions are the options the agent looks up in the launched
// arguments by text, before a container runtime reads them, without asking
// whether the argument is the value of the one before it. It removes --gpus
// and --runtime with the argument after them, which makes the arguments
// behind them read differently ("--label --gpus", "--label=x",
// "--label --privileged" runs a privileged container), and its udocker driver
// mounts the path of every --device.
var agentReadDockerOptions = []string{"--gpus", "--runtime", "--device"}

// launchedDockerArgs is the arguments the launch makes of docker_args rows.
// A row that begins with an option is split at its first space, the "option
// value" row the deploy form's editor allows. A space after "=" belongs to
// the value, and a row that names no option is passed as written. Nothing is
// unquoted.
func launchedDockerArgs(rows []string) []launchedDockerArg {
	var launched []launchedDockerArg
	for row, written := range rows {
		text := strings.TrimSpace(written)
		at := strings.IndexAny(text, " =")
		switch {
		case !strings.HasPrefix(text, "-"):
			launched = append(launched, launchedDockerArg{text: written, row: row})
		case at < 0 || text[at] == '=':
			launched = append(launched, launchedDockerArg{text: text, row: row})
		default:
			launched = append(launched, launchedDockerArg{text: text[:at], row: row},
				launchedDockerArg{text: strings.TrimSpace(text[at+1:]), row: row, inner: true})
		}
	}
	// Whether an argument is an option depends on the ones before it: in
	// "--label", "--label --privileged" docker reads the second --label as a
	// value and --privileged as an option. After an option not known here
	// both readings stay possible.
	asOption, asValue := true, false
	for i := range launched {
		launched[i].value, launched[i].maybeValue = !asOption, asValue
		nextOption, nextValue := asValue, false
		if asOption {
			takes, known := takesNextArgument(strings.TrimSpace(launched[i].text))
			nextOption = nextOption || !takes || !known
			nextValue = takes || !known
		}
		asOption, asValue = nextOption, nextValue
	}
	return launched
}

// splitDockerArgRows is the docker args the launch runs for the rows.
func splitDockerArgRows(rows []string) []string {
	var out []string // nil for no args, as the launch had before
	for _, arg := range launchedDockerArgs(rows) {
		out = append(out, arg.text)
	}
	return out
}

// launchedOptionValue is the value of the option at launched[index]: what the
// argument carries after "=" (or, in an inner argument, a space), else the
// next argument. next reports that it is the next one.
func launchedOptionValue(launched []launchedDockerArg, index int) (value string, next bool) {
	if value, inline := writtenOptionValue(strings.TrimSpace(launched[index].text)); inline {
		return value, false
	}
	if index+1 < len(launched) {
		return strings.TrimSpace(launched[index+1].text), true
	}
	return "", false
}

// missingOptionValue answers whether launched[index] is the last argument and
// an option that takes its value from the next one, and names that option.
// Behind an option not known here it is judged as an option: one that really
// is the value of that option can be written with "=". An option not known
// here may be a flag, so nothing is known to be missing after it.
func missingOptionValue(launched []launchedDockerArg, index int) (option string, missing bool) {
	if index != len(launched)-1 || launched[index].value {
		return "", false
	}
	token := strings.TrimSpace(launched[index].text)
	if takes, known := takesNextArgument(token); !takes || !known {
		return "", false
	}
	option, _, _ = dockerArgOption(token)
	return option, true
}

// flagDockerOptions take no value from the next argument, and
// valueDockerOptions do, in docker run and in nerdctl run alike. An option in
// neither is one launchedDockerArgs reads both ways.
var (
	flagDockerOptions = func() map[string]bool {
		flags := map[string]bool{
			"--detach": true, "--rm": true, "--publish-all": true, "--privileged": true, "--rootfs": true, "--use-api-socket": true,
			// nerdctl's global flags, which its run command takes too
			// (cmd/nerdctl/main.go, 1.7.6 to 2.1.6); docker run has none.
			"--debug": true, "--debug-full": true, "--insecure-registry": true, "--experimental": true, "--kube-hide-dupe": true,
		}
		for option, kind := range tenantDockerOptions {
			if kind == tenantFlag {
				flags[option] = true
			}
		}
		return flags
	}()
	valueDockerOptions = func() map[string]bool {
		values := map[string]bool{}
		for _, option := range []string{
			"--pid", "--security-opt", "--device", "--device-cgroup-rule", "--volumes-from", "--cgroup-parent", "--cidfile",
			"--label-file", "--pidfile", "--init-binary", "--ulimit", "--link", "--volume-driver", "--blkio-weight-device",
			"--device-read-bps", "--device-read-iops", "--device-write-bps", "--device-write-iops",
		} {
			values[option] = true
		}
		for option := range managedDockerOptions {
			values[option] = !flagDockerOptions[option]
		}
		for option, kind := range tenantDockerOptions {
			if kind != tenantFlag {
				values[option] = true
			}
		}
		return values
	}()
)

// shortFlagOptions are the docker run letters that take no value; the ones
// that do are shortValueOptions.
const shortFlagOptions = "itdPq"

// takesNextArgument answers whether docker reads the argument after token as
// its value; known is false when that depends on an option not known here.
func takesNextArgument(token string) (takes, known bool) {
	if !strings.HasPrefix(token, "-") {
		return false, true
	}
	if strings.HasPrefix(token, "--") {
		if strings.Contains(token, "=") || flagDockerOptions[token] {
			return false, true
		}
		return valueDockerOptions[token], valueDockerOptions[token]
	}
	for i := 1; i < len(token); i++ {
		if i+1 < len(token) && token[i+1] == '=' {
			return false, true
		}
		if strings.IndexByte(shortValueOptions, token[i]) >= 0 {
			return i+1 == len(token), true
		}
		if strings.IndexByte(shortFlagOptions, token[i]) < 0 {
			return false, false
		}
	}
	return false, len(token) > 1
}
