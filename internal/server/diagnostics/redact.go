package diagnostics

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/commandlog"
)

// sensitiveKey matches the names of fields and settings that hold a
// credential: tokens, secrets, passwords, keys, authorizations, and the hashes
// stored for them.
var sensitiveKey = regexp.MustCompile(`(?i)(token|secret|passw|credential|private_?key|api_?key|access_?key|secret_?key|auth|cookie|hash|signature|sealed)`)

// RedactedPrefix is how many leading characters of a credential a
// collection keeps: as many as a node token's log prefix, enough to match an
// API key or token with the prefix the console lists for it.
const RedactedPrefix = 8

// redactValue returns a credential cut to its first RedactedPrefix characters.
func redactValue(s string) string {
	if s == "" || s == commandlog.Redacted {
		return s
	}
	runes := []rune(s)
	if len(runes) <= RedactedPrefix {
		return "***"
	}
	return string(runes[:RedactedPrefix]) + "***"
}

// Redact is v as JSON with every credential-named field cut to its prefix.
// A string field holding JSON (a setting's value) is redacted inside too.
func Redact(v any) (any, error) {
	generic, err := asJSON(v)
	if err != nil {
		return nil, err
	}
	return redactWalk(generic, false), nil
}

func asJSON(v any) (any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return nil, err
	}
	return generic, nil
}

// launchRecords are the records that hold launch configurations: what a
// deployer typed into an environment, an argument list or a script. There a
// secret is not named by its field alone (["--api-key", "KEY"]), so they are
// read as launches too (redactLaunchRecords).
var launchRecords = map[string]bool{"deployments": true, "instances": true}

// redactLaunchRecords is Redact for launchRecords. A launch secret is
// replaced whole: no list in the console shows a prefix to match it with.
func redactLaunchRecords(v any) (any, error) {
	generic, err := asJSON(v)
	if err != nil {
		return nil, err
	}
	return redactWalk(redactLaunch(generic), false), nil
}

func redactLaunch(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			text, isText := child.(string)
			switch {
			case holdsText(child) && commandlog.RedactEnv(map[string]string{k: ""})[k] == commandlog.Redacted:
				t[k] = commandlog.Redacted
			case isText && k == "ExtraArgs" && !strings.HasPrefix(strings.TrimSpace(text), "["):
				// Arguments kept as text; left as written without a secret.
				words := strings.Fields(text)
				if safe := commandlog.RedactLaunchArgv(words); !slices.Equal(safe, words) {
					text = strings.Join(safe, " ")
				}
				t[k] = commandlog.RedactScript(text)
			default:
				t[k] = redactLaunch(child)
			}
		}
		return t
	case []any:
		words := make([]string, 0, len(t))
		for _, child := range t {
			if word, ok := child.(string); ok {
				words = append(words, word)
			}
		}
		if len(words) == len(t) {
			for i, word := range commandlog.RedactLaunchArgv(words) {
				t[i] = word
			}
			return t
		}
		for i, child := range t {
			t[i] = redactLaunch(child)
		}
		return t
	case string:
		if trimmed := strings.TrimSpace(t); strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			var inner any
			if json.Unmarshal([]byte(trimmed), &inner) == nil {
				out, _ := json.Marshal(redactLaunch(inner))
				return string(out)
			}
		}
		return commandlog.RedactScript(t)
	default:
		return v
	}
}

// holdsText reports whether a decoded JSON value may hold a secret: not a
// number, a switch or nothing.
func holdsText(v any) bool {
	switch t := v.(type) {
	case string:
		return t != ""
	case []any, map[string]any:
		return true
	}
	return false
}

func redactWalk(v any, sensitive bool) any {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			t[k] = redactWalk(child, sensitive || sensitiveKey.MatchString(k))
		}
		return t
	case []any:
		for i, child := range t {
			t[i] = redactWalk(child, sensitive)
		}
		return t
	case string:
		if trimmed := strings.TrimSpace(t); strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			var inner any
			if json.Unmarshal([]byte(trimmed), &inner) == nil {
				out, _ := json.Marshal(redactWalk(inner, sensitive))
				return string(out)
			}
		}
		if sensitive {
			return redactValue(t)
		}
		return t
	default:
		return v
	}
}

// RedactErrorText removes credentials from diagnostic error text and bounds its
// encoded size. Unlike Redact's JSON prefix contract, known secret values are
// removed entirely. Redaction precedes truncation so no partial secret escapes.
func RedactErrorText(text string, maxBytes int, secrets ...string) string {
	if maxBytes <= 0 {
		return ""
	}
	text = commandlog.RedactScript(text)
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "")
		}
	}
	if len(text) > maxBytes {
		text = text[:maxBytes]
	}
	return strings.ToValidUTF8(text, "")
}
