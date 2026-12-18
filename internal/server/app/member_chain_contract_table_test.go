//go:build linux && dqlite

package app

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/installscript"
)

// This file is the one table of what a cluster member's public listener
// answers: every member state against every class of path. The driver is
// member_chain_contract_test.go; it serves each state through the real chain
// and checks each cell, and then the readiness invariant of the state.
//
// The table holds only cells the code meets, each asserted unconditionally.
// Every other state x path pair is in chainGaps, naming the ticket or ADR
// whose change adds it; that change moves the pair into the table, failing
// before its fix. Gaps are never run; TestMemberOuterChainTableIsComplete
// requires the table and the gaps together to cover every pair once.

// chainPath is one class of path a client, an entry layer or an agent sends
// to a member's public listener.
type chainPath struct {
	name   string
	method string
	path   string
	// auth sends the administrator's session token.
	auth bool
	body string
	// header is sent as well.
	header map[string]string
	// agent is set on the agent connect paths: the cell is checked by an
	// agent's own connection code (checkAgent), or by the handshake's
	// answer when the member refuses it.
	agent string
}

const (
	agentCtrl = "ctrl"
	agentData = "data"
)

// chainPaths are the classes of path, each with one representative.
var chainPaths = []chainPath{
	{name: "public healthz", method: http.MethodGet, path: "/healthz"},
	{name: "member healthz", method: http.MethodGet, path: "/api/v1/healthz", auth: true},
	// The same, from a client that takes a compressed answer, as a browser
	// and Go's HTTP client do.
	{name: "member healthz, gzip", method: http.MethodGet, path: "/api/v1/healthz", auth: true, header: map[string]string{"Accept-Encoding": "gzip"}},
	{name: "readyz", method: http.MethodGet, path: "/api/v1/readyz"},
	{name: "upgrade progress", method: http.MethodGet, path: ClusterUpgradeProgressPath},
	{name: "member ask", method: http.MethodPost, path: memberAskPrefix + chainAskedModule, body: "question"},
	{name: "member route path", method: http.MethodGet, path: "/_member/elsewhere"},
	{name: "agent ctrl connect", method: http.MethodGet, path: agentConnectPath + "?lane=ctrl", agent: agentCtrl},
	{name: "agent data connect", method: http.MethodGet, path: agentConnectPath + "?lane=data", agent: agentData},
	// Business, in ADR 0109's classes: auth, a read and a write. Inference
	// (/v1/*) is not a column: this router has no data plane.
	{name: "auth", method: http.MethodGet, path: "/api/v1/auth/me", auth: true},
	{name: "business read", method: http.MethodGet, path: "/api/v1/nodes", auth: true},
	{name: "business write", method: http.MethodPost, path: "/api/v1/nodes", auth: true, body: `{"name":"chain-write","server_url":"https://gpuworks.example:8800"}`},
	// What a member serves to agents and browsers besides the API. ADR 0109
	// decision 4 classes them as business reads: a member that does not lead
	// forwards them, and a closed one refuses them.
	{name: "install script", method: http.MethodGet, path: "/install.sh"},
	{name: "agent download", method: http.MethodGet, path: "/dl/" + chainAgentName},
	// A browser opening the console.
	{name: "console page", method: http.MethodGet, path: "/", header: map[string]string{"Accept": "text/html"}},
}

// chainAskedModule is the module every member of the chain answers for, so
// a member question that reaches any member's route is seen.
const chainAskedModule = "chain_probe"

// The member states. Member 1 is the member under test; member 2 is the
// other member of the cluster.
const (
	stateLeader             = "leader"
	stateFollower           = "follower"
	stateNoGeneration       = "closed, no business generation"
	stateProofLapsed        = "closed, material proof lapsed"
	stateClusterUpgrade     = "closed for a cluster upgrade"
	stateLeaderUnknown      = "leader unknown"
	stateForwardUnreachable = "leader's member route unreachable"
	// ADR 0109 decision 9: a proof that ran out with no verdict keeps the
	// generation for a grace window; member 1 is in it, or member 1 is a
	// follower whose leader, member 2, is in it.
	stateProofGrace    = "closed, proof-expiry grace window"
	stateLeaderInGrace = "follower, leader in its proof-expiry grace window"
	// ADR 0109 decision 10: member 1's proof has less than the readiness
	// margin left; it still admits business.
	stateProofHeadroom = "follower, proof inside its readiness margin"
	// ADR 0109 decision 12: member 1's clock runs past the limit ahead of
	// the leader's.
	stateClockSkew = "follower, clock too far from the leader's"
	// ADR 0119: member 1's member certificate has expired, so the leader's
	// member route refuses its handshake.
	stateCertificateExpired = "follower, member certificate expired"
	// ADR 0109 decision 13: member 1's proof ran out while its renewals were
	// held up only by peers awaiting a cluster upgrade (rule 2); member 1
	// read the upgrade's end and has no generation yet (rule 3).
	stateUpgradeBlocked   = "closed, proof blocked by a cluster upgrade"
	stateUpgradeReopening = "reopening after a cluster upgrade"
)

var chainStates = []string{stateLeader, stateFollower, stateNoGeneration, stateProofLapsed, stateClusterUpgrade, stateLeaderUnknown, stateForwardUnreachable,
	stateProofGrace, stateLeaderInGrace, stateProofHeadroom, stateClockSkew, stateCertificateExpired, stateUpgradeBlocked, stateUpgradeReopening}

// chainGraceMember is, in the grace states, the member in the window.
var chainGraceMember = map[string]uint64{stateProofGrace: 1, stateLeaderInGrace: 2}

// chainWant is what one answer must be. Zero fields are not checked, except
// refusal and servedBy, which are always checked.
type chainWant struct {
	status int
	// refusal is the refusal code header; "" requires it absent, and
	// "a|b" takes either.
	refusal string
	// servedBy is the member whose API router answered; 0 requires that no
	// router answered.
	servedBy    uint64
	noStore     bool
	retryAfter  string
	contentType string
	// body is the exact body.
	body string
	// code is the product error code of a JSON error body.
	code string
	// fields are JSON members the body must have with these values; absent
	// are members it must not have.
	fields map[string]any
	absent []string
	// agentOn is, on an agent connect path the member accepts, the member
	// whose hub holds the agent's session (ctrl) or its attached data lane
	// (data); no other hub may hold it. agentNowhere instead requires that
	// no hub holds it while the agent keeps trying.
	agentOn      uint64
	agentNowhere bool
}

// chainInvariant is the readiness invariant of a state, in the place of a
// path class: GET /api/v1/readyz answers 200 exactly when a business request
// sent now is served.
const chainInvariant = "readyz agrees with business"

// The answers that repeat across states.
var (
	// liveOpen is the business service's own /healthz, with its counts.
	liveOpen = func(by uint64) chainWant {
		return chainWant{status: http.StatusOK, servedBy: by, contentType: "application/json",
			fields: map[string]any{"status": "ok", "version": chainVersion, "edition": chainEdition}}
	}
	// liveClosed is the gate's /healthz from the build alone.
	liveClosed = chainWant{status: http.StatusOK, noStore: true, contentType: "application/json",
		fields: map[string]any{"status": "ok", "version": chainVersion, "edition": chainEdition}, absent: []string{"nodes", "sessions"}}
	ready = func(by uint64) chainWant {
		return chainWant{status: http.StatusOK, servedBy: by, noStore: true, body: `{"status":"ready"}` + "\n"}
	}
	// notReady says when to come back, so an agent's connect returns then
	// rather than after its backoff; its body is the coded refusal (ADR 0109
	// decision 15, ADR 0147 decision 2).
	notReady = func(refusal string) chainWant {
		return chainWant{status: http.StatusServiceUnavailable, refusal: refusal, noStore: true, retryAfter: closedRetryAfter,
			contentType: "application/json", body: memberNotReadyWire + "\n"}
	}
	upgradeRefusal = chainWant{status: http.StatusServiceUnavailable, refusal: refusalClusterUpgrade, noStore: true, retryAfter: "5",
		code: "CLUSTER_UPGRADE_IN_PROGRESS"}
	progress = func(open bool) chainWant {
		return chainWant{status: http.StatusOK, noStore: true, contentType: "application/json", fields: map[string]any{"business_open": open}}
	}
	memberHealth = func(by uint64, businessReady bool) chainWant {
		return chainWant{status: http.StatusOK, servedBy: by, noStore: true, contentType: "application/json",
			fields: map[string]any{"status": "ok", "live": true, "business_ready": businessReady}}
	}
	// memberNotReady is member healthz on a member whose readiness refuses
	// on its forward path: neither ready nor a candidate for the entry.
	memberNotReady = func(by uint64) chainWant {
		want := memberHealth(by, false)
		want.fields["entry_candidate"] = false
		return want
	}
	// notPublic is a member route path on an open member: never forwarded,
	// never asked, and no router answers it.
	notPublic = chainWant{status: http.StatusNotFound}
	created   = func(by uint64) chainWant {
		return chainWant{status: http.StatusCreated, servedBy: by, contentType: "application/json"}
	}
	listed = func(by uint64) chainWant {
		return chainWant{status: http.StatusOK, servedBy: by, contentType: "application/json"}
	}
	me = func(by uint64) chainWant {
		return chainWant{status: http.StatusOK, servedBy: by, contentType: "application/json", fields: map[string]any{"username": "admin"}}
	}
	// clockRefusal is a member whose clock verdict is closed (ADR 0109
	// decision 12: after the upgrade window, the proof and the route).
	clockRefusal = chainWant{status: http.StatusServiceUnavailable, refusal: refusalClockSkew, noStore: true, retryAfter: closedRetryAfter,
		contentType: "application/json", code: "CLUSTER_CLOCK_SKEW"}
	installScript = func(by uint64) chainWant {
		return chainWant{status: http.StatusOK, servedBy: by, contentType: "text/x-shellscript", body: installscript.Script}
	}
	agentDownload = func(by uint64) chainWant {
		return chainWant{status: http.StatusOK, servedBy: by, contentType: "application/octet-stream", body: chainAgentBinary}
	}
	consolePage = func(by uint64) chainWant {
		return chainWant{status: http.StatusOK, servedBy: by, contentType: "text/html; charset=utf-8", body: chainConsoleIndex}
	}
	// upgradePage is what a browser gets in a cluster upgrade window: the
	// page that polls the progress document, still a 503 to an entry.
	upgradePage = chainWant{status: http.StatusServiceUnavailable, refusal: refusalClusterUpgrade, noStore: true, retryAfter: "5", contentType: "text/html; charset=utf-8"}
	// holds marks an invariant cell: the invariant has no answer of its own.
	holds = chainWant{}
)

// forwardedCells are the cells of an open member that does not lead for the
// paths it forwards to the leader, member 2.
func forwardedCells(cells map[string]chainWant) map[string]chainWant {
	cells["install script"] = installScript(2)
	cells["agent download"] = agentDownload(2)
	cells["console page"] = consolePage(2)
	return cells
}

// refusedCells sets want on every path a member refuses business on.
func refusedCells(cells map[string]chainWant, want chainWant, paths ...string) map[string]chainWant {
	for _, path := range paths {
		cells[path] = want
	}
	return cells
}

// businessPaths are the paths that follow business admission (ADR 0109
// decision 4) on an open member that does not lead.
var businessPaths = []string{"agent ctrl connect", "agent data connect", "auth", "business read", "business write",
	"install script", "agent download", "console page"}

// closedCells is every cell of a member whose gate refuses business, for
// the refusal it gives business requests. Member healthz is that refusal
// too: probe_member on a member whose business is closed answers with the
// closed refusal readyz gives (ADR 0109 decision 4).
func closedCells(refusal string) map[string]chainWant {
	refused := notReady(refusal)
	return map[string]chainWant{
		"public healthz":       liveClosed,
		"member healthz":       refused,
		"member healthz, gzip": refused,
		"readyz":               refused,
		"upgrade progress":     progress(false),
		"agent ctrl connect":   refused,
		"agent data connect":   refused,
		"auth":                 refused,
		"business read":        refused,
		"business write":       refused,
		"install script":       refused,
		"agent download":       refused,
		"console page":         refused,
		chainInvariant:         holds,
	}
}

// upgradeCells is every cell of a member whose business answers as a
// cluster upgrade.
func upgradeCells() map[string]chainWant {
	return map[string]chainWant{
		"public healthz":       liveClosed,
		"member healthz":       upgradeRefusal,
		"member healthz, gzip": upgradeRefusal,
		"readyz":               upgradeRefusal,
		"upgrade progress":     progress(false),
		"agent ctrl connect":   upgradeRefusal,
		"agent data connect":   upgradeRefusal,
		"auth":                 upgradeRefusal,
		"business read":        upgradeRefusal,
		"business write":       upgradeRefusal,
		"install script":       upgradeRefusal,
		"agent download":       upgradeRefusal,
		"console page":         upgradePage,
		chainInvariant:         holds,
	}
}

// chainExpectations is the table: state, then path class.
var chainExpectations = map[string]map[string]chainWant{
	stateLeader: {
		"public healthz":       liveOpen(1),
		"member ask":           notPublic,
		"member route path":    notPublic,
		"member healthz":       memberHealth(1, true),
		"member healthz, gzip": memberHealth(1, true),
		"readyz":               ready(1),
		"upgrade progress":     progress(true),
		"agent ctrl connect":   {agentOn: 1},
		"agent data connect":   {agentOn: 1},
		"auth":                 me(1),
		"business read":        listed(1),
		"business write":       created(1),
		"install script":       installScript(1),
		"agent download":       agentDownload(1),
		"console page":         consolePage(1),
		chainInvariant:         holds,
	},
	stateFollower: forwardedCells(map[string]chainWant{
		"public healthz":    liveOpen(1),
		"member ask":        notPublic,
		"member route path": notPublic,
		// Probes are answered by the member they ask about.
		"member healthz":       memberHealth(1, true),
		"member healthz, gzip": memberHealth(1, true),
		"readyz":               ready(1),
		"upgrade progress":     progress(true),
		// The ctrl lane stays with this member's relay, attached to the
		// leader's hub; the data lane is forwarded to the leader.
		"agent ctrl connect": {agentOn: 2},
		"agent data connect": {agentOn: 2},
		"auth":               me(2),
		"business read":      listed(2),
		"business write":     created(2),
		chainInvariant:       holds,
	}),
	stateNoGeneration: closedCells(refusalNoGeneration),
	// The first refusal after the proof runs out names it expired; the
	// admission it closed is then missing.
	stateProofLapsed: closedCells(refusalProofExpired + "|" + refusalProofMissing),
	// Both answer as the window does: the refusals a stalled proof gives
	// carry the upgrade's code.
	stateUpgradeBlocked:   upgradeCells(),
	stateUpgradeReopening: upgradeCells(),
	stateClusterUpgrade: {
		"public healthz":       liveClosed,
		"member healthz":       upgradeRefusal,
		"member healthz, gzip": upgradeRefusal,
		"readyz":               upgradeRefusal,
		"upgrade progress":     progress(false),
		"agent ctrl connect":   upgradeRefusal,
		"agent data connect":   upgradeRefusal,
		"auth":                 upgradeRefusal,
		"business read":        upgradeRefusal,
		"business write":       upgradeRefusal,
		"install script":       upgradeRefusal,
		"agent download":       upgradeRefusal,
		"console page":         upgradePage,
		chainInvariant:         holds,
	},
	stateLeaderUnknown: refusedCells(map[string]chainWant{
		"public healthz":    liveOpen(1),
		"member ask":        notPublic,
		"member route path": notPublic,
		// An observation that went stale says nothing about the cluster, so
		// readiness and the member's answers stay as a follower's (ADR 0106
		// decision 2, kept by ADR 0109): an ordinary slow election does not
		// take every member out of the entry. Business is refused until a
		// leader is observed. The state is a named exception to the readiness
		// invariant (ADR 0109 decision 3), so it has no invariant cell.
		"member healthz":       memberHealth(1, true),
		"member healthz, gzip": memberHealth(1, true),
		"readyz":               ready(1),
		"upgrade progress":     progress(true),
		"agent ctrl connect":   {agentNowhere: true},
		"agent data connect":   notReady(refusalNoKnownLeader),
		"auth":                 notReady(refusalNoKnownLeader),
		"business read":        notReady(refusalNoKnownLeader),
		"business write":       notReady(refusalNoKnownLeader),
	}, notReady(refusalNoKnownLeader), "install script", "agent download", "console page"),
	// The window refuses with proof_expired throughout, never with
	// proof_missing: the generation is kept, nothing is admitted.
	stateProofGrace: closedCells(refusalProofExpired),
	stateLeaderInGrace: refusedCells(map[string]chainWant{
		"public healthz":       liveOpen(1),
		"member ask":           notPublic,
		"member route path":    notPublic,
		"member healthz":       memberHealth(1, true),
		"member healthz, gzip": memberHealth(1, true),
		"readyz":               ready(1),
		"upgrade progress":     progress(true),
		// The relay holds the agent's connection while the leader's member
		// route refuses to attach it; no hub holds a session.
		"agent ctrl connect": {agentNowhere: true},
		// The leader's member route is up and refuses as its gate does: the
		// follower relays proof_expired, not leader_unreachable.
		"agent data connect": notReady(refusalProofExpired),
		"auth":               notReady(refusalProofExpired),
		"business read":      notReady(refusalProofExpired),
		"business write":     notReady(refusalProofExpired),
	}, notReady(refusalProofExpired), "install script", "agent download", "console page"),
	// A follower whose route to the leader is down refuses readiness,
	// business and a new agent connection at once with the same code (ADR
	// 0106), so readiness agrees with business.
	stateForwardUnreachable: routeDownCells(),
	// An expired member certificate fails the member route's handshake, and
	// so is a route that is down: readiness answers 503 at once rather than
	// hanging. It is the first state of such a member: replication fails
	// with the route, so its proof lapses next and a restart leaves it
	// closed (ADR 0119; decision 7 is how it comes back).
	stateCertificateExpired: routeDownCells(),
	// Readiness refuses inside the margin so an entry stops choosing the
	// member before its business closes (ADR 0109 decision 10); business is
	// still served, through the leader.
	stateProofHeadroom: forwardedCells(map[string]chainWant{
		"public healthz": liveOpen(1),
		"readyz":         notReady(refusalProofHeadroom),
		// business_ready follows readiness (ADR 0109 decision 3); business
		// itself, and with it the upgrade progress, is open.
		"member healthz":       memberNotReady(1),
		"member healthz, gzip": memberNotReady(1),
		"upgrade progress":     progress(true),
		"member ask":           notPublic,
		"member route path":    notPublic,
		"agent ctrl connect":   {agentOn: 2},
		"agent data connect":   {agentOn: 2},
		"auth":                 me(2),
		"business read":        listed(2),
		"business write":       created(2),
	}),
	// ADR 0109 decision 12: readiness, business and a new agent connection
	// are refused at once with CLUSTER_CLOCK_SKEW; liveness and the member's
	// own answers still answer, and say business is not ready and not open.
	stateClockSkew: refusedCells(map[string]chainWant{
		"public healthz":       liveOpen(1),
		"member healthz":       memberNotReady(1),
		"member healthz, gzip": memberNotReady(1),
		"upgrade progress":     progress(false),
		"readyz":               clockRefusal,
		"member ask":           notPublic,
		"member route path":    notPublic,
		chainInvariant:         holds,
	}, clockRefusal, businessPaths...),
}

// routeDownCells are the cells of a follower whose route to the leader is
// judged down.
func routeDownCells() map[string]chainWant {
	return refusedCells(map[string]chainWant{
		"public healthz": liveOpen(1),
		// The member's own answers follow readiness (GWKS-674).
		"member healthz":       memberNotReady(1),
		"member healthz, gzip": memberNotReady(1),
		"upgrade progress":     progress(false),
		"readyz":               notReady(refusalLeaderUnreachable),
		"member ask":           notPublic,
		"member route path":    notPublic,
		chainInvariant:         holds,
	}, notReady(refusalLeaderUnreachable), businessPaths...)
}

// chainGap is a state x path pair the table does not assert yet. It names
// the ticket or ADR whose change adds the cell; the expected answer is in
// that change's design, not here, and a gap is never run.
type chainGap struct {
	state, path, ticket string
}

// chainGaps are the pairs open work adds. Beside these, one cell asserts
// less than its ADR will: "agent ctrl connect" with the leader unknown only
// requires that no hub holds the session; ADR 0109 refuses it at once with
// no_known_leader.
//
// In the proof-lapsed state the generation stays installed: the test wires
// no invalidation, so the gate refuses on the proof alone, as it does in the
// moment before a member withdraws its generation.
var chainGaps = []chainGap{

	// ADR 0109 decision 4: no /_member/ path is answered on a public
	// listener in any state, so a closed member answers 404 too; today it
	// gives its closed refusal.
	{stateNoGeneration, "member ask", "ADR 0109"},
	{stateNoGeneration, "member route path", "ADR 0109"},
	{stateProofLapsed, "member ask", "ADR 0109"},
	{stateProofLapsed, "member route path", "ADR 0109"},
	{stateClusterUpgrade, "member ask", "ADR 0109"},
	{stateClusterUpgrade, "member route path", "ADR 0109"},
	{stateUpgradeBlocked, "member ask", "ADR 0109"},
	{stateUpgradeBlocked, "member route path", "ADR 0109"},
	{stateUpgradeReopening, "member ask", "ADR 0109"},
	{stateUpgradeReopening, "member route path", "ADR 0109"},

	// ADR 0109 decision 4, as for the other closed states.
	{stateProofGrace, "member ask", "ADR 0109"},
	{stateProofGrace, "member route path", "ADR 0109"},
	// ADR 0109 decision 9: a follower's readiness is its own proof and its
	// route to the leader, both good, while the leader in its grace window
	// refuses what the follower forwards. Decision 3 does not list this
	// exception; the cell stays a gap until the ADR says what readyz answers.
	{stateLeaderInGrace, chainInvariant, "ADR 0109"},

	// ADR 0109 (ADR 0106 decision 2): with the leader unknown readyz stays
	// 200 while business is refused. This is one of decision 3's intended
	// exceptions to the invariant; the cell stays a gap for as long as the
	// ADR keeps it.
	{stateLeaderUnknown, chainInvariant, "ADR 0109"},
	// ADR 0109 decision 3 names the readiness margin as an intended
	// exception too: readyz 503 while business is still served.
	{stateProofHeadroom, chainInvariant, "ADR 0109"},
}

// GWKS-660 (PR #335) adds a second axis, the listener function, rather than
// cells: on an address that does not serve a function, its paths are 404 on
// every member, open or closed, and never forwarded (business /api/ on a
// gateway-only address, /v1 on a console-only one, agent connect without
// agent).
