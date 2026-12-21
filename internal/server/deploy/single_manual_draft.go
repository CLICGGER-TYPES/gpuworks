package deploy

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	placementeval "gpuworks.ai/gpuworks/internal/server/placement"
)

// SingleLaunchScript is the shell script a single-node deployment's manual
// command starts from: the previewed launch's environment as exports, its
// preparation, and exec of its command. previewPort is the placeholder the
// preview wrote for the API port the platform assigns later
// (planning.PreviewAPIPort); the port flag carrying it is written with the
// API port variable instead, so the script keeps running on whatever port the
// platform assigns. A port the request's own command states is not the
// placeholder and stays as written: it is the port the deployment asks for
// (RequestedAPIPort), and the script asks for it too. A previewPort of 0
// replaces nothing: the request states the placeholder's number itself.
func SingleLaunchScript(env map[string]string, preStartScript string, preStartArgv, command []string, previewPort int) string {
	placeholder := strconv.Itoa(previewPort)
	if previewPort <= 0 {
		placeholder = ""
	}
	variable := variableReference(placementeval.VarAPIPort)
	words := make([]string, len(command))
	for index, word := range command {
		switch {
		case placeholder != "" && index > 0 && command[index-1] == apiPortFlag && word == placeholder:
			words[index] = variable
		case placeholder != "" && word == apiPortFlag+"="+placeholder:
			words[index] = apiPortFlag + "=" + variable
		default:
			words[index] = shellWord(word)
		}
	}
	lines := []string{"set -eu"}
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		lines = append(lines, "export "+key+"="+shellWord(env[key]))
	}
	if preStartScript != "" {
		lines = append(lines, preStartScript)
	} else if len(preStartArgv) > 0 {
		quoted := make([]string, len(preStartArgv))
		for index, word := range preStartArgv {
			quoted[index] = shellWord(word)
		}
		lines = append(lines, strings.Join(quoted, " "))
	}
	if len(words) > 0 {
		lines = append(lines, "exec "+strings.Join(words, " "))
	}
	return strings.Join(lines, "\n")
}

var plainShellWord = regexp.MustCompile(`^[A-Za-z0-9_./:@%+=,-]+$`)

// shellWord is word as the shell reads it back unchanged: as is when it has
// no character the shell treats specially, in single quotes otherwise.
func shellWord(word string) string {
	if plainShellWord.MatchString(word) {
		return word
	}
	return "'" + strings.ReplaceAll(word, "'", `'"'"'`) + "'"
}
