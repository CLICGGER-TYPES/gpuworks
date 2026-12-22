// Package commandlog provides consistent, credential-safe logging around
// external commands. Callers should create one Execution immediately before
// invoking the command and finish it exactly once with the captured output.
package commandlog

import (
	"log/slog"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const maxOutputTailBytes = 2048

var (
	// Any prefix before the credential's name counts, as sensitiveName reads
	// an argv: --hf-token and --admin-api-key are credentials too.
	sensitiveFlag = regexp.MustCompile(`(?i)(--(?:[a-z0-9]+[-_.])*(?:token|password|secret|api[-_]key|access[-_]key|private[-_]key(?:[-_]pem)?)(?:=|\s+))(?:'[^']*'|"[^"]*"|[^\s]+)`)
	// unprefixedFlag is sensitiveFlag for the bare names only (RedactOwnScript).
	unprefixedFlag = regexp.MustCompile(`(?i)(--(?:token|password|secret|api[-_]key|access[-_]key|private[-_]key(?:[-_]pem)?)(?:=|\s+))(?:'[^']*'|"[^"]*"|[^\s]+)`)
	sensitiveEnv   = regexp.MustCompile(`(?i)(\b[A-Z0-9_]*(?:TOKEN|PASSWORD|SECRET|API_KEY|ACCESS_KEY|PRIVATE_KEY)=)(?:'[^']*'|"[^"]*"|[^\s]+)`)
	sensitiveURL   = regexp.MustCompile(`(?i)([?&](?:token|password|secret|api[-_]key|access[-_]key)=)[^&\s'"]+`)
	urlUserinfo    = regexp.MustCompile(`(?i)(https?://)[^/@\s]+@`)
	authHeader     = regexp.MustCompile(`(?i)(authorization:\s*(?:bearer|basic)\s+)[^\s'"]+`)
	jsonSecretKey  = regexp.MustCompile(`(?i)"[^"]*(?:token|password|secret|api[-_]?key|access[-_]?key|private[-_]?key)[^"]*"\s*:`)
	// A program that prints its own configuration writes a credential as a
	// quoted key and its value (a Python dict, JSON) or as name=value with the
	// value a list or a quoted string (an argparse Namespace). The key is
	// captured so only a name that is a credential's (sensitiveName) is
	// redacted: "max_tokens" keeps its value. Only a quoted or list value is
	// taken, so prose that merely names a key is left as it is.
	quotedKeyValue = regexp.MustCompile(`((?:'([^'\n]{1,64})'|"([^"\n]{1,64})")\s*:\s*)(\[[^\]\n]*\]|'[^'\n]*'|"[^"\n]*")`)
	namedListValue = regexp.MustCompile(`(\b([A-Za-z][A-Za-z0-9_.-]{0,63})=)(\[[^\]\n]*\]|'[^'\n]*'|"[^"\n]*")`)
	// Tokens recognisable by their own shape wherever they appear.
	knownTokenShape = regexp.MustCompile(`\b(?:hf_[A-Za-z0-9]{20,}|sk-[A-Za-z0-9_-]{16,})`)
	scriptSecret    = regexp.MustCompile(`(?im)(?:^|[;\s])(?:export\s+)?[A-Z0-9_]*(?:TOKEN|PASSWORD|SECRET|API_KEY|ACCESS_KEY|PRIVATE_KEY)\s*=`)
)

const redactedValue = Redacted

// Redacted is what a secret is replaced with in a logged command.
const Redacted = "<redacted>"

type Execution struct {
	command string
	started time.Time
	once    sync.Once
}

func Start(command string) *Execution {
	execution := &Execution{command: Redact(command), started: time.Now()}
	slog.Info("external command started", "command", execution.command)
	return execution
}

func (e *Execution) Finish(output string, err error) {
	e.once.Do(func() {
		attrs := []any{
			"command", e.command,
			"duration", time.Since(e.started).String(),
			"output_bytes", len(output),
		}
		if err != nil {
			attrs = append(attrs, "err", err, "output_tail", outputTail(output))
			slog.Warn("external command failed", attrs...)
			return
		}
		slog.Info("external command finished", attrs...)
	})
}

func Redact(command string) string { return redactText(command, sensitiveFlag) }

func redactText(command string, flag *regexp.Regexp) string {
	if plainWord(command) {
		return command
	}
	command = redactNamed(quotedKeyValue, command)
	command = redactNamed(namedListValue, command)
	command = knownTokenShape.ReplaceAllString(command, redactedValue)
	command = flag.ReplaceAllString(command, `${1}<redacted>`)
	command = sensitiveEnv.ReplaceAllStringFunc(command, func(match string) string {
		name, value, _ := strings.Cut(match, "=")
		if strings.HasPrefix(value, redactedValue) {
			return match // already redacted as a list or quoted value above
		}
		return name + "=" + redactedValue
	})
	command = sensitiveURL.ReplaceAllString(command, `${1}<redacted>`)
	command = urlUserinfo.ReplaceAllString(command, `${1}<redacted>@`)
	return authHeader.ReplaceAllString(command, `${1}<redacted>`)
}

// plainWord reports whether no pattern of this package can match text: each
// needs an "=", a ":" or a blank, or a token recognisable by its own shape.
// Most words of a launch command (a flag, a number, a path) are plain, and an
// instance list redacts thousands of commands in one request.
func plainWord(text string) bool {
	return !strings.ContainsAny(text, "=: \t\n\f\r") && !strings.Contains(text, "hf_") && !strings.Contains(text, "sk-")
}

// redactNamed replaces the value of every "name value" pair pattern finds
// whose name is a credential's. The pattern's first group is everything up to
// the value; the name is its first non-empty group after that.
func redactNamed(pattern *regexp.Regexp, text string) string {
	return pattern.ReplaceAllStringFunc(text, func(match string) string {
		groups := pattern.FindStringSubmatch(match)
		name := ""
		for _, group := range groups[2 : len(groups)-1] {
			if group != "" {
				name = group
				break
			}
		}
		if !sensitiveName(name) {
			return match
		}
		return groups[1] + redactedValue
	})
}

// RedactArgv removes credentials without flattening argv into a command line.
// Keeping the slice shape intact matters to launch observation: callers must
// be able to distinguish executable and argument boundaries after redaction.
func RedactArgv(argv []string) []string { return redactArgv(argv, sensitiveFlag) }

func redactArgv(argv []string, flag *regexp.Regexp) []string {
	if argv == nil {
		return nil
	}
	out := make([]string, len(argv))
	redactNext := false
	redactScriptNext := false
	for i, token := range argv {
		if redactNext {
			out[i] = redactedValue
			redactNext = false
			continue
		}
		if redactScriptNext {
			out[i] = redactScript(token, flag)
			redactScriptNext = false
			continue
		}
		// udocker states a variable as one --env=K=V argument; the key is
		// what follows --env=, and a credential's value is redacted whole,
		// spaces included.
		if assignment, ok := strings.CutPrefix(token, "--env="); ok {
			if key, _, ok := strings.Cut(assignment, "="); ok && sensitiveName(key) {
				out[i] = "--env=" + key + "=" + redactedValue
				continue
			}
		}
		if key, _, ok := strings.Cut(token, "="); ok && sensitiveName(strings.TrimLeft(key, "-")) {
			if strings.ContainsAny(key, shellSyntax) {
				// A script or command line that is one word: what stands before
				// the first "=" may hold a secret of its own.
				out[i] = redactScript(token, flag)
				continue
			}
			out[i] = key + "=" + redactedValue
			continue
		}
		trimmed := strings.TrimSpace(token)
		if (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) && jsonSecretKey.MatchString(trimmed) {
			out[i] = redactedValue
			continue
		}
		out[i] = redactText(token, flag)
		if strings.HasPrefix(token, "-") && sensitiveName(strings.TrimLeft(token, "-")) {
			redactNext = true
		}
		if token == "-c" && i > 0 && isShellExecutable(argv[i-1]) {
			redactScriptNext = true
		}
	}
	return out
}

// RedactLaunchArgv is RedactArgv for the argv of a launch. A flag may take
// several values (vLLM reads --api-key KEY KEY), so every word up to the next
// flag is the secret's.
func RedactLaunchArgv(argv []string) []string {
	out := RedactArgv(argv)
	for i := 0; i+1 < len(argv); i++ {
		// A script after -c is redacted whole too, and is one word.
		if !strings.HasPrefix(argv[i], "-") || argv[i] == "-c" || out[i] != argv[i] || out[i+1] != redactedValue {
			continue
		}
		for i += 2; i < len(argv) && !strings.HasPrefix(argv[i], "-"); i++ {
			out[i] = redactedValue
		}
		i-- // the next flag, read by the loop
	}
	return out
}

// RedactOwnScript and RedactOwnArgv redact a command for a reader who may
// read its secrets, and who saves the result as a command to run again (the
// template export): a credential flag counts under its bare name (--api-key),
// not under a prefixed one (--hf-token "$HF_TOKEN"), which stays as written.
func RedactOwnScript(script string) string { return redactScript(script, unprefixedFlag) }

// RedactOwnArgv is RedactOwnScript for an argv.
func RedactOwnArgv(argv []string) []string { return redactArgv(argv, unprefixedFlag) }

// RedactEnv preserves environment key presence while removing sensitive
// values. The returned map never aliases the input.
func RedactEnv(env map[string]string) map[string]string {
	if env == nil {
		return nil
	}
	out := make(map[string]string, len(env))
	for key, value := range env {
		if sensitiveName(key) {
			out[key] = redactedValue
			continue
		}
		out[key] = redactStructuredValue(value)
	}
	return out
}

// RedactScript applies text redaction before a script is logged, persisted, or
// returned through an API. Structured argv/env should use their own helpers.
func RedactScript(script string) string { return redactScript(script, sensitiveFlag) }

func redactScript(script string, flag *regexp.Regexp) string {
	if plainWord(script) {
		return script
	}
	// Shell syntax is too broad to safely preserve around a secret assignment:
	// quoted values may span lines, use heredocs, or expand indirectly. Once a
	// sensitive assignment or private-key block is present, redact the script as
	// one value instead of pretending partial regex replacement is complete.
	upper := strings.ToUpper(script)
	if scriptSecret.MatchString(script) || jsonSecretKey.MatchString(script) || strings.Contains(upper, "BEGIN PRIVATE KEY") || strings.Contains(upper, "BEGIN RSA PRIVATE KEY") {
		return redactedValue
	}
	return redactText(script, flag)
}

// RedactStructured clones JSON-shaped data while removing secrets at every
// depth. It is intended for API projections of arbitrary maps and slices where
// neither the producer nor the reader can assume a fixed schema.
func RedactStructured(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, child := range typed {
			if sensitiveName(key) {
				out[key] = redactedValue
				continue
			}
			out[key] = RedactStructured(child)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for index, child := range typed {
			out[index] = RedactStructured(child)
		}
		return out
	case string:
		return RedactScript(typed)
	default:
		return value
	}
}

func redactStructuredValue(value string) string {
	trimmed := strings.TrimSpace(value)
	if (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) && jsonSecretKey.MatchString(trimmed) {
		return redactedValue
	}
	return Redact(value)
}

func isShellExecutable(value string) bool {
	switch strings.ToLower(filepath.Base(strings.TrimSpace(value))) {
	case "sh", "bash", "zsh", "dash", "ash", "ksh":
		return true
	default:
		return false
	}
}

// nameSeparators writes the separators of a credential's name one way.
var nameSeparators = strings.NewReplacer("-", "_", ".", "_")

func sensitiveName(name string) bool {
	normalized := strings.ToLower(nameSeparators.Replace(strings.TrimSpace(name)))
	switch normalized {
	case "token", "password", "secret", "api_key", "access_key", "private_key", "private_key_pem", "authorization":
		return true
	}
	return strings.HasSuffix(normalized, "_token") ||
		strings.HasSuffix(normalized, "_password") ||
		strings.HasSuffix(normalized, "_secret") ||
		strings.HasSuffix(normalized, "_api_key") ||
		strings.HasSuffix(normalized, "_access_key") ||
		strings.HasSuffix(normalized, "_private_key")
}

func outputTail(output string) string {
	output = strings.TrimSpace(output)
	if len(output) <= maxOutputTailBytes {
		return output
	}
	return "..." + output[len(output)-maxOutputTailBytes:]
}
