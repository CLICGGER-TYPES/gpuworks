package officialspec

import (
	"regexp"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
)

// harmlessValue is a value that can name neither code nor a place to load it
// from.
var harmlessValue = regexp.MustCompile(`^(?i:[0-9]+(\.[0-9]+)?|true|false)$`)

// HighRiskParts are the fields of a launch's high risks by what makes each of
// them one, for telling which risks one launch has that another has not. A
// risk's ID covers the whole text of its field, so it changes with a harmless
// argument beside the risky one; here a field of arguments is one entry per
// risky option with its value. The IDs people accept are not affected.
func HighRiskParts(sp ic.InferenceSpec) map[string]string {
	out := map[string]string{}
	for _, risk := range DeploymentRisks(sp) {
		if risk.Level != "high" || risk.Field == "spec.docker_args" {
			continue
		}
		parts := []string{risk.ID}
		switch {
		case risk.Code == "privileged_args":
			parts = privilegedOptions(sp.Args, false)
		case risk.Code == "custom_entrypoint" && risk.Field == "spec.args":
			parts = commandParts(sp.Args)
		}
		for _, part := range parts {
			out[risk.Code+"|"+risk.Field+"|"+part] = risk.Field
		}
	}
	// The signed rules and the list of harmless options each name options the
	// other does not; an option is the same part whichever risk shows it.
	docker := privilegedOptions(sp.DockerArgs, true)
	for _, item := range deploy.UncontainedDockerArgs(sp.DockerArgs) {
		docker = append(docker, item.Key())
	}
	for _, part := range docker {
		out["docker_option|spec.docker_args|"+part] = "spec.docker_args"
	}
	return out
}

// privilegedOptions are the options runtimeFlags reports in args, each with
// its value. An argument is kept whole, since only a part of it may be the
// option. remote includes the ones that allow remote code.
func privilegedOptions(args []string, remote bool) []string {
	type word struct {
		text string
		arg  int
	}
	var words []word
	for i, arg := range args {
		for _, text := range strings.Fields(arg) {
			words = append(words, word{text, i})
		}
	}
	var out []string
	for i, w := range words {
		name, value, inline := strings.Cut(strings.ToLower(w.text), "=")
		next := w.arg
		if !inline && i+1 < len(words) {
			value, next = strings.ToLower(words[i+1].text), words[i+1].arg
		}
		privileged, allowsRemote := runtimeFlag(name, value)
		if !privileged && !(remote && allowsRemote) {
			continue
		}
		part := args[w.arg]
		if next != w.arg && privileged && takesNextWord(name) {
			part += "=" + args[next]
		}
		out = append(out, part)
	}
	return out
}

// takesNextWord reports whether a privileged option written without "=" has
// its value in the next word: --privileged is a switch, and a short option may
// have its value attached.
func takesNextWord(name string) bool {
	if strings.HasPrefix(name, "--") {
		return name != "--privileged"
	}
	return strings.IndexAny(name[1:], shortValued) == len(name)-2
}

// commandParts are the parts of a command line that is a risk as a whole: the
// program with its positional arguments, and every option but a long one
// whose value is a number or a boolean.
func commandParts(args []string) []string {
	var out, program []string
	for i := 0; i < len(args); i++ {
		if !strings.HasPrefix(args[i], "-") {
			program = append(program, args[i])
			continue
		}
		name, value, inline := strings.Cut(args[i], "=")
		if !inline && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			i++
			value = args[i]
		}
		if !strings.HasPrefix(name, "--") || !harmlessValue.MatchString(value) {
			out = append(out, name+"="+value)
		}
	}
	return append(out, "program "+strings.Join(program, "\x00"))
}
