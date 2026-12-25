package api

// auditExemptCategory is why a write route leaves no audit event, a closed set
// (ADR 0104 decision 4 and its 2026-12-20 revision, item 5).
type auditExemptCategory string

const (
	// auditProbeOrHealth: a health check or a probe.
	auditProbeOrHealth auditExemptCategory = "probe or health"
	// auditReadOnlyCompute: a computation in the server that is a POST only
	// for its body. It writes nothing, calls no node (not even to read) and
	// sends nothing outside.
	auditReadOnlyCompute auditExemptCategory = "read-only compute"
	// auditDataPlane: inference, which is metered by request (ADR 0103).
	auditDataPlane auditExemptCategory = "data plane or inference"
	// auditSessionChunk: a chunk of an upload whose session is audited.
	auditSessionChunk auditExemptCategory = "chunk of an audited session"
	// auditAgentTelemetry: what a machine observed about itself. It never
	// writes what an administrator sets, a credential or a node.
	auditAgentTelemetry auditExemptCategory = "agent telemetry"
	// auditSessionKeepAlive: extends the caller's own session.
	auditSessionKeepAlive auditExemptCategory = "session keep-alive"
	// auditRetiredRoute: only answers 410. Its refusal is not exempt.
	auditRetiredRoute auditExemptCategory = "retired route"
	// auditNarrowSkip: a single route the ADR names, in none of the others.
	auditNarrowSkip auditExemptCategory = "narrow skip"
)

// auditExemption is one entry of auditExemptRoutes.
type auditExemption struct {
	category auditExemptCategory
	reason   string
	// writes are the tables the handler, or the work it starts, may write all
	// the same, resolves says that it may ask DNS, and fetches that it may
	// read the release channel. TestAuditExemptRoutesChangeNothing allows
	// nothing else, and scripts/auditroutes asks for a record in
	// scripts/arch-constraints.md when any of them changes.
	writes   []string
	resolves bool
	fetches  bool
}

// auditExemptRoutes is the closed list of write routes whose success leaves no
// audit event, by "METHOD pattern", or "* pattern" for a mount of every
// method. A route that changes the database, uses a credential or reaches a
// node is never put here for being called often or by the console.
//
// TestEveryWriteRouteAppendsAuditEvent holds every other write route to an
// event. The budget audit_exempt_routes counts the entries, and a new one needs
// its reason in scripts/arch-constraints.md.
var auditExemptRoutes = map[string]auditExemption{
	// A temporary exception to the rule above, until the server checks in the
	// background by itself (ADR 0104, 2026-12-20 revision, item 5).
	"POST /api/v1/updates/prefetch": {category: auditProbeOrHealth, fetches: true, writes: []string{"notice_reads"},
		reason: "the sign-in page starts the server's own cached check for updates and notices, which prunes the read marks of notices no longer published; nobody is signed in"},

	"POST /api/v1/agent-upgrades/preview": {category: auditReadOnlyCompute,
		reason: "judges from the server's facts which nodes an upgrade would take; starts nothing"},
	"POST /api/v1/agent-upgrades/{id}/continue-preview": {category: auditReadOnlyCompute,
		reason: "judges from the server's facts which nodes of a batch an upgrade would take again; starts nothing"},
	"POST /api/v1/deployments/{id}/units/suggest": {category: auditReadOnlyCompute,
		reason: "proposes nodes for one more replica from the server's facts"},
	"POST /api/v1/inference-templates/evaluate": {category: auditReadOnlyCompute,
		reason: "judges templates against the server's facts; imports nothing"},
	"POST /api/v1/kube/precheck": {category: auditReadOnlyCompute,
		reason: "renders a check script from the form; contacts no cluster"},
	"POST /api/v1/networks/{id}/tests/estimate": {category: auditReadOnlyCompute,
		reason: "estimates how long a network test would take; runs none"},
	"POST /api/v1/server/outbound-policy/check": {category: auditReadOnlyCompute, resolves: true,
		reason: "judges host names against the outbound policy; it resolves them and connects to none"},
	"POST /api/v1/mcp": {category: auditReadOnlyCompute,
		reason: "the envelope of an MCP client's call; a change it makes is a request to that change's own route, recorded there"},

	"* /v1/*": {category: auditDataPlane,
		reason: "inference through the gateway; the batch and file writes under it are routes of their own"},
	"* /serve/*": {category: auditDataPlane,
		reason: "inference through the gateway, by deployment"},
	"* /api/v1/playground/v1/*": {category: auditDataPlane,
		reason: "the console's inference through the gateway"},
	"POST /api/v1/ai/ask": {category: auditDataPlane,
		reason: "a question to the assistant; a change it makes is a request to that change's own route, recorded there"},

	"POST /api/v1/kube/conflict": {category: auditAgentTelemetry,
		reason: "an agent reports that its node is taken; kept in memory only"},
	"POST /api/v1/slurm/gpu-nodes": {category: auditAgentTelemetry, writes: []string{"slurm_gpu_nodes"},
		reason: "an agent reports the GPU nodes Slurm lists; it replaces only its own cluster's rows of them"},

	"POST /api/v1/auth/activity": {category: auditSessionKeepAlive,
		reason: "someone is at the console; it extends only the caller's own session"},

	"PUT /api/v1/nodes/{uuid}/network": {category: auditRetiredRoute,
		reason: "removed: answers 410"},
	"POST /api/v1/pull/registry-credentials": {category: auditRetiredRoute,
		reason: "removed: answers 410"},
	"PUT /api/v1/pull/registry-credentials/{id}": {category: auditRetiredRoute,
		reason: "removed: answers 410"},
	"DELETE /api/v1/pull/registry-credentials/{id}": {category: auditRetiredRoute,
		reason: "removed: answers 410"},
	"POST /api/v1/pull/registry-credentials/{id}/test": {category: auditRetiredRoute,
		reason: "removed: answers 410"},

	"* /*": {category: auditNarrowSkip,
		reason: "the console's files, served for any method"},
	"POST /api/v1/cluster/enrollment/certificate/recover": {category: auditNarrowSkip,
		reason: "issues the public certificate of an admitted key again; the admission has its event, and the caller is unknown"},
}

// auditExempts reports whether the route method pattern, as the router
// registers it, leaves no audit event.
func auditExempts(method, pattern string) bool {
	_, ok := auditExemptionOf(method, pattern)
	return ok
}

func auditExemptionOf(method, pattern string) (auditExemption, bool) {
	if e, ok := auditExemptRoutes[method+" "+pattern]; ok {
		return e, true
	}
	e, ok := auditExemptRoutes["* "+pattern]
	return e, ok
}
