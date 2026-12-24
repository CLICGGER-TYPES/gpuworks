// Package logredact removes credentials from what the server logs about a
// request.
//
// It is a leaf: it imports only the standard library.
package logredact

import (
	"regexp"
	"strings"
)

var sensitiveFields = map[string]struct{}{
	"authorization": {}, "cookie": {}, "credentials": {}, "env": {},
	"extra_args": {}, "docker_args": {}, "pre_start_script": {},
}

// JSON replaces, in a decoded JSON value, what a log must not hold: the values
// of fields that carry credentials or free-form configuration, the values of
// header sets, and the user and password of a URL.
func JSON(value any) {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			switch text, isText := child.(string); {
			case sensitiveField(key):
				typed[key] = "[REDACTED]"
			case headersField(key):
				typed[key] = headers(child)
			case isText:
				typed[key] = withoutUserinfo(text)
			default:
				JSON(child)
			}
		}
	case []any:
		for i, child := range typed {
			if text, ok := child.(string); ok {
				typed[i] = withoutUserinfo(text)
				continue
			}
			JSON(child)
		}
	}
}

// headersField names a set of HTTP headers the server is told to send (the
// telemetry collector's): the names say what is configured, the values are
// credentials more often than not.
func headersField(key string) bool {
	normalized := strings.ToLower(strings.TrimSpace(key))
	return normalized == "headers" || strings.HasSuffix(normalized, "_headers")
}

// headers keeps the header names and drops every value, whether the headers
// are a list of {name, value} or a map of name to value. Headers in any other
// shape are dropped whole: where the names end and the values begin is not
// known.
func headers(value any) any {
	switch typed := value.(type) {
	case nil:
		return nil
	case map[string]any:
		for name := range typed {
			typed[name] = "[REDACTED]"
		}
		return typed
	case []any:
		for i, header := range typed {
			entry, ok := header.(map[string]any)
			if !ok {
				typed[i] = "[REDACTED]"
				continue
			}
			for key, value := range entry {
				if strings.ToLower(key) != "name" && value != nil {
					entry[key] = "[REDACTED]"
				}
			}
		}
		return typed
	}
	return "[REDACTED]"
}

// userinfo is the user and password of a URL: what stands between
// the scheme and the last @ before the path, query or fragment begins (a
// password may itself hold an @).
var userinfo = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^/?#\s]*@`)

// withoutUserinfo is text without the user and password of its URLs.
func withoutUserinfo(text string) string {
	return userinfo.ReplaceAllString(text, "${1}[REDACTED]@")
}

func sensitiveField(key string) bool {
	normalized := strings.ToLower(strings.TrimSpace(key))
	if _, ok := sensitiveFields[normalized]; ok {
		return true
	}
	return strings.Contains(normalized, "password") ||
		strings.Contains(normalized, "secret") ||
		strings.Contains(normalized, "private_key") ||
		// An SSH key given to install an agent is a private key under
		// another name (ssh_key_pem).
		strings.Contains(normalized, "ssh_key") ||
		strings.Contains(normalized, "api_key") ||
		strings.Contains(normalized, "credential") ||
		normalized == "token" || strings.HasSuffix(normalized, "_token")
}
