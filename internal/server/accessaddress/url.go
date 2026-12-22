package accessaddress

import (
	"net/url"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
)

// NormalizeURL validates and canonicalizes an access address using the exact
// same rules as provision.NormalizeInstallServerURL (ADR 0153 decision 1), lowercasing
// scheme and host so mixed-case hostnames match consistently.
func NormalizeURL(raw string) (normalized string, parsed *url.URL, reason string, ok bool) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", nil, "empty", false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", nil, "not_absolute_url", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", nil, "unsupported_scheme", false
	}
	if u.User != nil {
		return "", nil, "userinfo_not_allowed", false
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", nil, "query_or_fragment_not_allowed", false
	}
	if u.Hostname() == "" {
		return "", nil, "missing_host", false
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n <= 0 || n > 65535 {
			return "", nil, "invalid_port", false
		}
	}
	u.Scheme = scheme
	u.Host = strings.ToLower(u.Host)
	normalized = strings.TrimRight(u.String(), "/")
	return normalized, u, "", true
}

// CanonicalURL returns a scheme/host-lowercased, trailing-slash-trimmed server
// URL for case-insensitive host comparison against Hello.ServerURL and stored
// entry URLs.
func CanonicalURL(raw string) string {
	if norm, _, _, ok := NormalizeURL(raw); ok {
		return norm
	}
	v := proto.NormalizeServerURL(raw)
	if v == "" {
		return ""
	}
	u, err := url.Parse(v)
	if err != nil {
		return v
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	return strings.TrimRight(u.String(), "/")
}
