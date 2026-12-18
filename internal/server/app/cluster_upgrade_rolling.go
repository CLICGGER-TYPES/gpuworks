//go:build linux && dqlite

package app

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/version"
)

// A cluster upgrade that does not change the schema replaces the members
// one after the other while they serve. Nothing in the database marks it:
// it shows only in the members running different builds. The progress
// document asks the other members which build they run, over the member
// route, and reports a rolling upgrade while they differ
// (docs/adr/0123-member-file-stream.md, decision 6).

// memberBuildPath is the member route's question "which build do you run".
const memberBuildPath = memberRoutePrefix + "build"

// memberBuildTimeout bounds the question to each member.
const memberBuildTimeout = time.Second

// memberBuild names this executable's build: its release and its commit.
func memberBuild() string { return version.Version + " " + version.Commit }

// serveBuild answers a peer which build this member runs. A member whose
// business is closed does not answer (ADR 0151 decision 2).
func (f *memberForward) serveBuild(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if f.businessClosed != nil && f.businessClosed() {
		http.Error(w, "member business is closed", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, f.ownBuild())
}

func (f *memberForward) ownBuild() string {
	f.mu.Lock()
	b := f.build
	f.mu.Unlock()
	if b != "" {
		return b
	}
	return memberBuild()
}

func (f *memberForward) setBuild(b string) {
	f.mu.Lock()
	f.build = b
	f.mu.Unlock()
}

// peerBuilds asks every other member with a route which build it runs, and
// counts those that run this member's build and those that run another.
// A member that does not answer counts in neither. ok is false while the
// route has no transport or no other member: then nobody was asked, and a
// count would say the others are not on target.
func (f *memberForward) peerBuilds(ctx context.Context) (same, other int, ok bool) {
	f.mu.Lock()
	self, peers := f.id, make([]uint64, 0, len(f.routes))
	for id := range f.routes {
		if id != self {
			peers = append(peers, id)
		}
	}
	configured := f.peerTLS != nil
	f.mu.Unlock()
	if !configured || len(peers) == 0 {
		return 0, 0, false
	}
	own := f.ownBuild()
	var sameN, otherN atomic.Int32
	var wg sync.WaitGroup
	for _, id := range peers {
		wg.Go(func() {
			build, ok := f.askBuild(ctx, id)
			switch {
			case !ok:
			case build == own:
				sameN.Add(1)
			default:
				otherN.Add(1)
			}
		})
	}
	wg.Wait()
	return int(sameN.Load()), int(otherN.Load()), true
}

func (f *memberForward) askBuild(ctx context.Context, member uint64) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, memberBuildTimeout)
	defer cancel()
	f.mu.Lock()
	address := f.routes[member]
	f.mu.Unlock()
	proxy := f.proxyTo(member)
	if proxy == nil || address == "" {
		return "", false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+address+memberBuildPath, nil)
	if err != nil {
		return "", false
	}
	resp, err := proxy.Transport.RoundTrip(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512))
	if err != nil || resp.StatusCode != http.StatusOK {
		return "", false
	}
	return strings.TrimSpace(string(body)), true
}

// memberRoute holds the member route of the generation that serves now; the
// closed member and its generations share one.
type memberRoute struct{ current atomic.Pointer[memberForward] }

// followMemberRoute has the gate read route, the member route of whichever
// generation serves: the progress document counts the builds it reaches,
// and business it refuses on the forward path is not open. Nil does nothing.
func (g *businessHandlerGate) followMemberRoute(route *memberRoute) {
	if route == nil {
		return
	}
	g.route = route
	if g.upgradeProgress != nil {
		g.upgradeProgress.builds = route.builds
	}
}

// builds is the progress document's look at the other members' builds:
// this member counts as running its own build. ok is false while no route
// serves or the route cannot ask the others yet.
func (m *memberRoute) builds(ctx context.Context) (same, other int, ok bool) {
	if m == nil {
		return 0, 0, false
	}
	forward := m.current.Load()
	if forward == nil {
		return 0, 0, false
	}
	same, other, ok = forward.peerBuilds(ctx)
	if !ok {
		return 0, 0, false
	}
	return same + 1, other, true
}
