//go:build linux && dqlite

package app

import (
	"net/http"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/accessaddress"
	"gpuworks.ai/gpuworks/internal/server/obsreplica"
)

// memberRoutePrefix starts every path the member route answers itself
// rather than forwarding. A member's public listener answers none of them.
const memberRoutePrefix = "/_member/"

// memberRoutePath reports a path only the member route answers.
func memberRoutePath(r *http.Request) bool {
	return strings.HasPrefix(r.URL.Path, memberRoutePrefix)
}

// serveOwn answers a member's own call on the member route: whichever member
// it reaches answers it, whether or not that member leads. Anything else on
// the route is not found.
func (f *memberForward) serveOwn(w http.ResponseWriter, r *http.Request) {
	switch path := r.URL.Path; {
	case strings.HasPrefix(path, memberAskPrefix):
		// A question to a module (member_ask.go).
		f.serveAsk(w, r)
	case strings.HasPrefix(path, memberFilePrefix):
		// A file a peer streams is kept by the member it reaches
		// (member_files_route.go).
		f.serveFile(w, r)
	case strings.HasPrefix(path, memberBundleStreamPrefix):
		// A diagnostics collection kept here, streamed to the member a
		// client asked (member_diagnostics_stream.go).
		f.serveBundleStream(w, r)
	case strings.HasPrefix(path, obsreplica.SyncPathPrefix):
		// Incremental live observability replication and stats.db catch-up
		// (ADR 0155, member_obs_sync_dqlite.go).
		f.serveObsSync(w, r)
	case path == memberReachPath:
		// The probe of the route.
		f.serveReach(w, r)
	case path == memberBuildPath:
		// Which build this member runs, for the progress document of a
		// rolling upgrade (cluster_upgrade_rolling.go).
		f.serveBuild(w, r)
	case path == memberStallsPath:
		// When this member's database last stalled past the election
		// timeout, for a leader that hands over (member_stalls_route.go).
		f.serveStalls(w, r)
	case path == accessaddress.MemberEntryAddressesPath:
		// Which requested IPs this member holds on local interfaces and its
		// agent HTTP listeners, plus checker nonce pre-registration (ADR 0153).
		f.serveEntryAddresses(w, r)
	default:
		http.NotFound(w, r)
	}
}
