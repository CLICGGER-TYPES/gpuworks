package deploy

import (
	"iter"
	"maps"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
)

// HideEnv returns a detached copy of env with every value replaced by
// RedactedValue, whatever its name or value looks like: what a caller who may
// not edit the deployment reads of its environment (ADR 0133, 2026-12-22
// supplement). Names stay, and so does an empty value, which says nothing.
func HideEnv(env map[string]string) map[string]string {
	if env == nil {
		return nil
	}
	out := make(map[string]string, len(env))
	for name, value := range env {
		out[name] = hiddenValue(value)
	}
	return out
}

func hiddenValue(value string) string {
	if value == "" {
		return ""
	}
	return RedactedValue
}

// EnvHider hides environment values where a launch states them outside its
// env maps: as container arguments (--env NAME=value) and as assignments of
// the deployment's own variables in a command or a script (export NAME=value).
// It knows the variables by the names it was given.
//
// It hides values only; secrets of other kinds are RedactLaunch*'s, which is
// applied to its result: a redacted text no longer shows where a value ends.
type EnvHider struct {
	names map[string]bool
	// unassignable are the names no shell assigns (with a dot or a dash). A
	// script that mentions one is not judged.
	unassignable []string
}

// NewEnvHider returns a hider that knows the variables of envs.
func NewEnvHider(envs ...map[string]string) *EnvHider {
	h := &EnvHider{names: map[string]bool{}}
	for _, env := range envs {
		h.AddNames(maps.Keys(env))
	}
	return h
}

// AddNames makes names the deployment's own variables.
func (h *EnvHider) AddNames(names iter.Seq[string]) {
	for name := range names {
		if name == "" || h.names[name] {
			continue
		}
		h.names[name] = true
		if !isEnvAssignment(name + "=") {
			h.unassignable = append(h.unassignable, name)
		}
	}
}

// AddDockerArgs makes the variables docker args state the deployment's own.
func (h *EnvHider) AddDockerArgs(args []string) {
	eachWord(args, true, func(_ int, _, assignment string, env bool) {
		if name, _, stated := strings.Cut(assignment, "="); env && stated {
			h.AddNames(slices.Values([]string{name}))
		}
	})
}

// Argv hides the environment values in the words of a command.
func (h *EnvHider) Argv(argv []string) []string { return h.words(argv, false) }

// DockerArgs is Argv for docker run options, whose short options combine
// (-ite NAME=value).
func (h *EnvHider) DockerArgs(args []string) []string { return h.words(args, true) }

func (h *EnvHider) words(words []string, docker bool) []string {
	out := slices.Clone(words)
	eachWord(words, docker, func(index int, prefix, rest string, env bool) {
		if !env {
			out[index] = h.word(rest)
			return
		}
		if name, value, stated := strings.Cut(rest, "="); stated {
			out[index] = prefix + name + "=" + hiddenValue(value)
		}
	})
	return out
}

// ArgsText is Argv for arguments kept as text (extra_args). Text with nothing
// to hide comes back as it was written; text that cannot be read as arguments
// is hidden whole.
func (h *EnvHider) ArgsText(text string) string {
	args, err := ParseArgsText(text)
	if err != nil {
		return RedactedValue
	}
	hidden := h.Argv(args)
	if slices.Equal(hidden, args) {
		return text
	}
	return FormatArgsText(hidden)
}

// Value hides the environment values in the decoded JSON value of the launch
// setting key: every value of an "env" object, the value of any key that is a
// variable's name, and the rest as the words or the text it is.
func (h *EnvHider) Value(key string, value any) any {
	switch typed := value.(type) {
	case map[string]any:
		if typed == nil {
			return value
		}
		out := make(map[string]any, len(typed))
		for name, child := range typed {
			switch {
			case key != "env" && !h.names[name]:
				out[name] = h.Value(name, child)
			case child == nil || child == "":
				out[name] = child
			default:
				out[name] = RedactedValue
			}
		}
		return out
	case []any:
		out := make([]any, len(typed))
		words := make([]string, 0, len(typed))
		for i, item := range typed {
			out[i] = h.Value("", item)
			if word, ok := item.(string); ok {
				words = append(words, word)
			}
		}
		if len(words) == len(typed) {
			for i, word := range h.words(words, key == "docker_args") {
				out[i] = word
			}
		}
		return out
	case string:
		if key == "pre_start_script" {
			return h.Script(typed)
		}
		return h.word(typed)
	default:
		return value
	}
}

// Launch hides the environment values of a resolved launch.
func (h *EnvHider) Launch(in proto.ResolvedLaunch) proto.ResolvedLaunch {
	out := in
	out.Env = HideEnv(in.Env)
	out.EnvLayers.System = HideEnv(in.EnvLayers.System)
	out.EnvLayers.Template = HideEnv(in.EnvLayers.Template)
	out.EnvLayers.User = HideEnv(in.EnvLayers.User)
	out.Entrypoint, out.Argv, out.PreStartArgv = h.Argv(in.Entrypoint), h.Argv(in.Argv), h.Argv(in.PreStartArgv)
	out.PreStartScript = h.Script(in.PreStartScript)
	out.DockerArgs = h.DockerArgs(in.DockerArgs)
	return out
}

// Observation hides the environment values of a runtime observation.
func (h *EnvHider) Observation(in proto.InstanceRuntimeObservation) proto.InstanceRuntimeObservation {
	out := in
	out.Container.Env, out.Image.Env, out.Process.Env = HideEnv(in.Container.Env), HideEnv(in.Image.Env), HideEnv(in.Process.Env)
	out.Container.Entrypoint, out.Container.Cmd, out.Container.Args = h.Argv(in.Container.Entrypoint), h.Argv(in.Container.Cmd), h.Argv(in.Container.Args)
	out.Image.Entrypoint, out.Image.Cmd = h.Argv(in.Image.Entrypoint), h.Argv(in.Image.Cmd)
	out.Process.Argv = h.Argv(in.Process.Argv)
	return out
}

// HiddenLaunchCommand is the command in starts, entrypoint and arguments, as
// a caller who may not edit the deployment reads it.
func HiddenLaunchCommand(in proto.ResolvedLaunch) []string {
	h := NewEnvHider(in.Env)
	h.AddDockerArgs(in.DockerArgs)
	return RedactLaunchArgv(h.Argv(slices.Concat(in.Entrypoint, in.Argv)))
}

// eachWord calls visit for every word. env marks one that is, or carries
// after prefix, the operand of an --env option; rest is the word without
// prefix.
func eachWord(words []string, docker bool, visit func(index int, prefix, rest string, env bool)) {
	operand := false
	for i, word := range words {
		if operand && strings.Contains(word, "=") {
			visit(i, "", word, true)
			operand = false
			continue
		}
		prefix, inline, next := envOption(strings.TrimSpace(word), docker)
		operand = next
		if inline {
			visit(i, prefix, strings.TrimSpace(word)[len(prefix):], true)
			continue
		}
		visit(i, "", word, false)
	}
}

// envOption reads word as the option that sets a container variable: inline
// when its operand is in the word itself, after prefix, and next when it is
// the word after.
func envOption(word string, docker bool) (prefix string, inline, next bool) {
	option := ""
	switch {
	case strings.HasPrefix(word, "--env"):
		option = "--env"
	case strings.HasPrefix(word, "-e"):
		option = "-e"
	case docker && strings.HasPrefix(word, "-") && !strings.HasPrefix(word, "--"):
		// Options that take no value may come before e in one word.
		rest := strings.TrimLeft(word[1:], "ditPq")
		if !strings.HasPrefix(rest, "e") {
			return "", false, false
		}
		option = word[:len(word)-len(rest)+1]
	default:
		return "", false, false
	}
	rest := word[len(option):]
	if rest == "" {
		return "", false, true
	}
	operand := strings.TrimLeft(rest, "= \t")
	// Only docker reads an operand joined to the option (-eNAME=value);
	// --env-file and an engine's own -each are other options.
	if len(operand) == len(rest) && (!docker || option == "--env") {
		return "", false, false
	}
	return word[:len(word)-len(operand)], true, false
}

// assignmentPrefixes are what may stand before NAME=value in one word.
var assignmentPrefixes = []string{"", "-e", "-e=", "--env="}

// word hides the environment values in one word of a command: an assignment
// of an own variable to the end of the word, blanks included, as env and
// docker read it, and anything else as a script.
func (h *EnvHider) word(word string) string {
	if !strings.ContainsAny(word, "=: \t\r\n\"'") {
		return word // names a variable at most
	}
	for _, prefix := range assignmentPrefixes {
		assignment, ok := strings.CutPrefix(word, prefix)
		if !ok {
			continue
		}
		if name, value, stated := strings.Cut(assignment, "="); stated && h.names[name] {
			return prefix + name + "=" + hiddenValue(value)
		}
	}
	return h.Script(word)
}

// Script hides the values a shell script assigns to the deployment's own
// variables. A script that mentions one in any way but a reference ($NAME,
// ${NAME}) or an assignment whose value plainly ends is hidden whole: shell
// syntax is too broad to guess where a value is.
func (h *EnvHider) Script(script string) string {
	if len(h.names) == 0 || h.mentions(script) == 0 && h.mentions(unquoted(script)) == 0 {
		return script
	}
	hidden, judged, ok := h.hideAssignments(script)
	if !ok || h.mentions(hidden) != judged || h.mentions(unquoted(hidden)) != judged {
		return RedactedValue
	}
	return hidden
}

var quoting = strings.NewReplacer("\\\n", "", `\`, "", `"`, "", `'`, "")

// unquoted is script without its quoting, so a name split by it
// (MY_"CRED"=x) is seen.
func unquoted(script string) string { return quoting.Replace(script) }

// mentions counts the own variables text names other than as a reference.
func (h *EnvHider) mentions(text string) int {
	count := 0
	for _, name := range h.unassignable {
		count += strings.Count(text, name)
	}
	for i := 0; i < len(text); {
		if !shellNamePart(text[i]) {
			i++
			continue
		}
		start := i
		for i < len(text) && shellNamePart(text[i]) {
			i++
		}
		before, name := text[:start], text[start:i]
		if strings.HasSuffix(before, "-") && !h.names[name] {
			name = strings.TrimPrefix(name, "e") // -eNAME=value
		}
		reference := strings.HasSuffix(before, "$") || strings.HasSuffix(before, "${") && strings.HasPrefix(text[i:], "}")
		if h.names[name] && !reference {
			count++
		}
	}
	return count
}

// hideAssignments replaces the value of every assignment of an own variable
// that starts an unquoted word of script and counts them. ok is false when
// the end of a value or of a quote is not plain.
func (h *EnvHider) hideAssignments(script string) (hidden string, judged int, ok bool) {
	if strings.Contains(script, "<<") {
		return "", 0, false // a here-document's lines are not words
	}
	var out strings.Builder
	copied := 0
	wordStart := true
	for i := 0; i < len(script); {
		if wordStart {
			if value := h.assignedAt(script, i); value > 0 {
				end, plain := plainValueEnd(script, value)
				if !plain {
					return "", 0, false
				}
				if text := script[value:end]; text != "" && text != `''` && text != `""` {
					out.WriteString(script[copied:value])
					out.WriteString(RedactedValue)
					copied = end
				}
				judged++
				i, wordStart = end, false
				continue
			}
		}
		switch char := script[i]; {
		case char == '#' && wordStart:
			length := strings.IndexByte(script[i:], '\n')
			if length < 0 {
				length = len(script) - i
			}
			i += length
		case char == '\\':
			wordStart = wordStart && strings.HasPrefix(script[i:], "\\\n")
			i += 2
		case char == '\'':
			length := strings.IndexByte(script[i+1:], '\'')
			if length < 0 {
				return "", 0, false
			}
			i, wordStart = i+length+2, false
		case char == '"':
			end := doubleQuoteEnd(script, i)
			if end < 0 {
				return "", 0, false
			}
			i, wordStart = end, false
		default:
			wordStart = strings.IndexByte(" \t\r\n;&|()", char) >= 0
			i++
		}
	}
	out.WriteString(script[copied:])
	return out.String(), judged, true
}

// assignedAt is where the value starts of the assignment of an own variable
// that starts at i, 0 for none.
func (h *EnvHider) assignedAt(script string, i int) int {
	for _, prefix := range assignmentPrefixes {
		if !strings.HasPrefix(script[i:], prefix) {
			continue
		}
		start := i + len(prefix)
		end := start
		for end < len(script) && shellNamePart(script[end]) {
			end++
		}
		if end < len(script) && script[end] == '=' && h.names[script[start:end]] {
			return end + 1
		}
	}
	return 0
}

// plainValueEnd is where the assigned value that starts at start ends: one
// quoted text, or a run of characters the shell does not treat specially
// (a $NAME reference aside), up to a blank or an operator. ok is false for
// any other value.
func plainValueEnd(script string, start int) (end int, ok bool) {
	end = start
	if strings.HasPrefix(script[start:], RedactedValue) {
		end += len(RedactedValue)
	} else if start < len(script) && (script[start] == '\'' || script[start] == '"') {
		quote := script[start]
		length := strings.IndexByte(script[start+1:], quote)
		if length < 0 {
			return 0, false
		}
		end = start + length + 2
		text := script[start:end]
		if quote == '"' && (strings.ContainsAny(text, "\\`") || strings.Contains(text, "$(") || strings.Contains(text, "${")) {
			return 0, false
		}
	} else {
		for end < len(script) && plainValueByte(script[end]) {
			end++
		}
	}
	return end, end == len(script) || strings.IndexByte(" \t\r\n;&|)", script[end]) >= 0
}

func plainValueByte(char byte) bool {
	return shellNamePart(char) || char >= 0x80 || strings.IndexByte("./:@%+=,-$#~*?[]!^", char) >= 0
}

// doubleQuoteEnd is the index after the double-quoted text that starts at
// start, -1 when it does not end or holds a substitution that may quote.
func doubleQuoteEnd(script string, start int) int {
	for i := start + 1; i < len(script); i++ {
		switch script[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		case '`':
			return -1
		case '$':
			rest := script[i+1:]
			if strings.HasPrefix(rest, "(") {
				return -1
			}
			if name, ok := strings.CutPrefix(rest, "{"); ok {
				length := 0
				for length < len(name) && shellNamePart(name[length]) {
					length++
				}
				if !strings.HasPrefix(name[length:], "}") {
					return -1
				}
			}
		}
	}
	return -1
}
