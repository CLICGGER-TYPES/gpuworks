//go:build linux && dqlite

package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// memberBundleStreamPrefix is the member route's path a member streams
// another's ready diagnostics collection on (ADR 0120 decision 3):
//
//	GET /_member/stream/diagnostics/<id>
//
// A question on the route is bounded (MemberQuestionLimit); an archive is
// not, so it has a path of its own. Like every path on the route it is
// served only for a member's own call, to an admitted member's certificate,
// by the member it reaches.
const memberBundleStreamPrefix = memberRoutePrefix + "stream/diagnostics/"

// serveBundleStream streams a ready collection this member keeps; 404 when
// it keeps none of that id ready.
func (f *memberForward) serveBundleStream(w http.ResponseWriter, r *http.Request) {
	if memberCallOf(r.Context()) != memberCallOwn || r.Method != http.MethodGet || f.bundles == nil {
		http.NotFound(w, r)
		return
	}
	file, b, err := f.bundles(strings.TrimPrefix(r.URL.Path, memberBundleStreamPrefix))
	if err != nil {
		http.Error(w, "no such diagnostics collection ready here", http.StatusNotFound)
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", "application/gzip")
	http.ServeContent(w, r, "", b.CreatedAt, file)
}

// openBundle asks member for its ready collection id and answers the
// stream, which the caller closes, and its length (-1 when not given).
func (f *memberForward) openBundle(ctx context.Context, member uint64, id string) (io.ReadCloser, int64, error) {
	f.mu.Lock()
	configured := f.peerTLS != nil
	f.mu.Unlock()
	if !configured {
		return nil, 0, ErrMemberRouteNotReady
	}
	proxy := f.proxyTo(member)
	if proxy == nil {
		return nil, 0, fmt.Errorf("%w: member %d has no route", ErrMemberUnreachable, member)
	}
	f.mu.Lock()
	address := f.routes[member]
	f.mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+address+memberBundleStreamPrefix+id, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := proxy.Transport.RoundTrip(req)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: member %d: %v", ErrMemberUnreachable, member, err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return resp.Body, resp.ContentLength, nil
	case http.StatusNotFound:
		_ = resp.Body.Close()
		return nil, 0, diagnostics.ErrBundleNotFound
	}
	_ = resp.Body.Close()
	return nil, 0, fmt.Errorf("%w: member %d answered %d", ErrMemberUnreachable, member, resp.StatusCode)
}

// streamMemberBundle is memberBundles.OpenBundle on a cluster member.
func (a *App) streamMemberBundle(ctx context.Context, member uint64, id string) (io.ReadCloser, int64, error) {
	forward, err := a.memberRouteForward()
	if err != nil {
		return nil, 0, err
	}
	return forward.openBundle(ctx, member, id)
}

// routeMembers are the members this member's route knows: the membership
// it last confirmed, named by database address, or, while it has none
// recent enough, the members it has routes to, named by id. This member is
// marked Self.
func (a *App) routeMembers(context.Context) ([]memberdata.Member, error) {
	forward, err := a.memberRouteForward()
	if err != nil {
		return nil, err
	}
	self := forward.memberID()
	if self == 0 {
		return nil, ErrMemberRouteNotReady
	}
	if forward.members != nil {
		if members, ok := forward.members(); ok {
			out := make([]memberdata.Member, 0, len(members))
			for _, m := range members {
				out = append(out, memberdata.Member{ID: m.ID, Name: memberdata.MemberName(m.ID, m.Address), Self: m.ID == self})
			}
			return out, nil
		}
	}
	forward.mu.Lock()
	out := []memberdata.Member{{ID: self, Name: memberdata.MemberName(self, ""), Self: true}}
	for id := range forward.routes {
		if id != self {
			out = append(out, memberdata.Member{ID: id, Name: memberdata.MemberName(id, "")})
		}
	}
	forward.mu.Unlock()
	return out, nil
}

// memberRouteForward is this member's route, or why there is none.
func (a *App) memberRouteForward() (*memberForward, error) {
	runtime, ok := a.ha.(*memberRuntime)
	if !ok || runtime.bundle == nil {
		return nil, ErrNotClusterMember
	}
	if runtime.forward == nil {
		return nil, ErrMemberRouteNotReady
	}
	return runtime.forward, nil
}

// ownBundle opens a ready collection this member keeps, for a peer.
func (a *App) ownBundle(id string) (*os.File, diagnostics.Bundle, error) {
	if a.bundles == nil || a.bundles.Local == nil {
		return nil, diagnostics.Bundle{}, os.ErrNotExist
	}
	return a.bundles.Local.OpenBundle(id)
}
