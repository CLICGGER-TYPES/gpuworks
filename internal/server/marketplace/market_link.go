package marketplace

import (
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

var marketHostLabel = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// splitMarketURL returns a comparison key and the untouched path. In
// particular an empty query or fragment must not disappear during parsing.
func splitMarketURL(raw string) (string, string) {
	if strings.ContainsAny(raw, "%?#\\") {
		return "", ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host == "" || strings.HasSuffix(u.Host, ":") {
		return "", ""
	}
	host := u.Hostname()
	if strings.HasPrefix(u.Host, "[") {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() {
			return "", ""
		}
		host = ip.String()
	} else {
		if len(host) > 253 {
			return "", ""
		}
		for _, label := range strings.Split(host, ".") {
			if !marketHostLabel.MatchString(label) {
				return "", ""
			}
		}
	}
	port := "443"
	if u.Port() != "" {
		n, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || n == 0 {
			return "", ""
		}
		port = strconv.Itoa(int(n))
	}
	return net.JoinHostPort(strings.ToLower(host), port), u.Path
}

// ResolveLink only selects a configured alias. The normal detail request
// independently authorizes and verifies the release against that Hub.
func (p *Previews) ResolveLink(raw []byte) (dto.CommunityRelease, error) {
	hub, err := p.resolveHub("")
	if err != nil {
		return dto.CommunityRelease{}, previewError(err)
	}
	var req dto.CommunityResolveLinkRequest
	if strictJSON(raw, &req) == nil {
		origin, path := splitMarketURL(req.Link)
		ids, ok := strings.CutPrefix(path, "/import/")
		plan, release, pair := strings.Cut(ids, "/")
		if origin != "" && ok && pair && idPattern.MatchString(plan) && idPattern.MatchString(release) {
			if origin != p.marketOrigin {
				return dto.CommunityRelease{}, previewError(ErrHub)
			}
			return dto.CommunityRelease{Hub: hub, PlanID: plan, ReleaseID: release}, nil
		}
	}
	return dto.CommunityRelease{}, messages.NewProductError(messages.ErrorCommunityLinkInvalid, "invalid market import link", nil)
}
