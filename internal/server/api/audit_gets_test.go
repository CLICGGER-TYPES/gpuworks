package api

import (
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"
)

// auditedReads are the reads that are recorded all the same: they copy a
// node's files out.
var auditedReads = []string{"GET /api/v1/storages/{id}/files/download"}

// auditedGets are the GET routes that act. They are GETs because a WebSocket
// and a browser's redirect are.
var auditedGets = []string{
	"GET /api/v1/auth/complete",
	"GET /api/v1/nodes/{uuid}/terminal",
}

// auditUnrecordedGets are the GETs that change something and leave no event,
// each with its reason. They count towards the budget audit_exempt_routes, and
// a new one needs its reason in scripts/arch-constraints.md.
var auditUnrecordedGets = map[string]string{
	"GET /api/v1/agent/connect":             "a node's agent connects and reports what it observes of its own machine",
	"GET /api/v1/storages/settings":         "fills in the control plane's id the first time it is missing: a default of the server, not something the caller does",
	"GET /api/v1/community/plans":           "may move the server's own checkpoint of when it last verified the publisher's signed listing; nothing the caller chose",
	"GET /api/v1/community/plans/{plan_id}": "may move the server's own checkpoint of when it last verified the publisher's signed listing; nothing the caller chose",
	"GET /slurm/setup.sh":                   "spends the one-time code of a setup command, kept in memory; the nodes it sets up are recorded when they enroll",
}

// auditUnprovenGets are the GETs that change nothing as far as their code was
// read, but that TestReadRoutesSendNothing cannot run to an answer or does not
// walk: what each does. A GET that acts is not put here but on auditedGets.
var auditUnprovenGets = map[string]string{
	"GET /api/v1/agent-upgrades":                          "reads the upgrade batches and the nodes' versions",
	"GET /api/v1/agent-upgrades/summary":                  "reads the upgrade batches and the nodes' versions",
	"GET /api/v1/agent-upgrades/{id}":                     "reads the upgrade batches and the nodes' versions",
	"GET /api/v1/agent-upgrades/{id}/items":               "reads the upgrade batches and the nodes' versions",
	"GET /api/v1/analytics/gpu-time":                      "reads the statistics",
	"GET /api/v1/analytics/gpus":                          "reads the statistics",
	"GET /api/v1/analytics/key-usage":                     "reads the statistics",
	"GET /api/v1/analytics/quality":                       "reads the statistics",
	"GET /api/v1/analytics/usage":                         "reads the statistics",
	"GET /api/v1/auth/sign-in/start":                      "sets the browser's binding cookie and redirects; the sign-in is recorded where it completes",
	"GET /api/v1/batches":                                 "reads the batches the caller may see",
	"GET /api/v1/batches/dictionary":                      "reads the batches the caller may see",
	"GET /api/v1/batches/{id}":                            "reads the batches the caller may see",
	"GET /api/v1/batches/{id}/files/{kind}":               "copies a batch's own file from the server's disk",
	"GET /api/v1/cluster/members":                         "reads the members and their admissions",
	"GET /api/v1/data-retention":                          "reads the retention settings and the sizes of the stores",
	"GET /api/v1/data-retention/status":                   "reads the retention settings and the sizes of the stores",
	"GET /api/v1/deployments/{id}/draft":                  "renders the deployment as a request to edit",
	"GET /api/v1/diagnostics/bundles/{id}/download":       "copies a collection from the disk of the member that keeps it; making it is a write of its own",
	"GET /api/v1/diagnostics/bundles/{id}":                "reads which member keeps a collection",
	"GET /api/v1/experience":                              "reads the state of the demonstration environment",
	"GET /api/v1/images/community/browse":                 "reads a public registry's tags",
	"GET /api/v1/images/nodes/{uuid}/runtime-images":      "asks the node with a read-only call which images it has",
	"GET /api/v1/inference-templates/weight-source-probe": "reads a model hub's description of a declared weight source",
	"GET /api/v1/instances/{uuid}/logs":                   "streams a container's log from its node",
	"GET /api/v1/kube/clusters/{uuid}/manifest":           "shows an administrator the manifest with the cluster's enrollment token; its use is recorded where a node enrolls",
	"GET /api/v1/kube/clusters/{uuid}/rollout":            "reads the state of the cluster's agents at the cloud provider",
	"GET /api/v1/metrics/plugins":                         "reads the plugins' counters",
	"GET /api/v1/models/catalog":                          "reads a model hub's list",
	"GET /api/v1/monitor/deployments/{id}":                "reads the metric store and the request records",
	"GET /api/v1/monitor/deployments/{id}/latency":        "reads the metric store and the request records",
	"GET /api/v1/monitor/deployments/{id}/requests":       "reads the metric store and the request records",
	"GET /api/v1/monitor/deployments/{id}/signals":        "reads the metric store and the request records",
	"GET /api/v1/monitor/distributions":                   "reads the metric store and the request records",
	"GET /api/v1/monitor/requests/lookup":                 "reads the metric store and the request records",
	"GET /api/v1/nodes/{uuid}/fs":                         "asks the node with a read-only call for a directory's entries",
	"GET /api/v1/nodes/{uuid}/health-checks":              "reads the card checks the server keeps",
	"GET /api/v1/nodes/{uuid}/health-checks/detail":       "asks the node with a read-only call for a check's last run",
	"GET /api/v1/nodes/{uuid}/health-records":             "reads the card checks the server keeps",
	"GET /api/v1/nodes/{uuid}/network":                    "removed: answers 410",
	"GET /api/v1/nodes/{uuid}/ssh":                        "reads the node's SSH settings, with the secrets left out",
	"GET /api/v1/peer-transfers":                          "reads the transfers under way from memory",
	"GET /api/v1/playground/openapi.json":                 "serves the gateway's API description",
	"GET /api/v1/plugins":                                 "reads the installed packages, their state and the package lists on the server's disk",
	"GET /api/v1/plugins/catalog":                         "reads the installed packages, their state and the package lists on the server's disk",
	"GET /api/v1/plugins/overrides":                       "reads the installed packages, their state and the package lists on the server's disk",
	"GET /api/v1/plugins/{id}/impact":                     "reads the installed packages, their state and the package lists on the server's disk",
	"GET /api/v1/plugins/{id}/logs":                       "streams a plugin's log",
	"GET /api/v1/plugins/{id}/state":                      "reads the installed packages, their state and the package lists on the server's disk",
	"GET /api/v1/providers/{id}":                          "reads a cloud account's settings, with the secret left out",
	"GET /api/v1/providers/{id}/clusters":                 "reads the cloud account's clusters at the provider",
	"GET /api/v1/providers/{id}/hpc-clusters":             "reads the cloud account's clusters at the provider",
	"GET /api/v1/pull/registry-credentials":               "removed: answers 410",
	"GET /api/v1/slurm/clusters/{uuid}/setup":             "shows an administrator the setup command with the cluster's enrollment token; its use is recorded where a node enrolls",
	"GET /api/v1/ssh-key":                                 "reads the platform's public key",
	"GET /api/v1/storages/{id}/files":                     "asks the node with a read-only call for a directory's entries",
	"GET /api/v1/telemetry/export":                        "reads the export settings",
	"GET /api/v1/updates/server/versions":                 "reads the release channel",
	"GET /api/v1/usage-report/preview":                    "renders the report the server would send; sends nothing",
	"GET /healthz":                                        "answers that the server is alive",
	"GET /install.sh":                                     "serves the install script",
	"GET /kube/check.sh":                                  "renders a script or a manifest for the holder of a cluster's enrollment token; its use is recorded where a node enrolls",
	"GET /kube/manifest.yaml":                             "renders a script or a manifest for the holder of a cluster's enrollment token; its use is recorded where a node enrolls",
	"GET /slurm/check.sh":                                 "renders a script or a manifest for the holder of a cluster's enrollment token; its use is recorded where a node enrolls",
	"GET /slurm/token-status":                             "answers whether an enrollment token still holds, and notes in memory that a node asked",
	"GET /v1/batches":                                     "reads the batches and files of the key's owner",
	"GET /v1/batches/{id}":                                "reads the batches and files of the key's owner",
	"GET /v1/files":                                       "reads the batches and files of the key's owner",
	"GET /v1/files/{id}":                                  "reads the batches and files of the key's owner",
	"GET /v1/files/{id}/content":                          "reads the batches and files of the key's owner",
}

// auditGetLists says why a GET may leave no event, or that it leaves one.
type auditGetLists struct {
	audited              []string
	unrecorded, unproven map[string]string
	// proven are the read routes a test sends and sees change nothing;
	// excluded says why the others are not among them.
	proven   map[string]bool
	excluded map[string]string
	exempts  func(method, pattern string) bool
}

// problems is what is wrong with the lists for the reads among routes: each is
// proven to change nothing, served by a mount that is exempt, or on exactly one
// of the three lists, and one known to write or to send is not called unproven.
func (l auditGetLists) problems(routes []string) []string {
	var problems []string
	known := map[string]bool{}
	for _, route := range routes {
		method, pattern, _ := strings.Cut(route, " ")
		switch method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
		default:
			continue
		}
		known[route] = true
		listed := 0
		if slices.Contains(l.audited, route) {
			listed++
		}
		for _, list := range []map[string]string{l.unrecorded, l.unproven} {
			if reason, ok := list[route]; ok {
				listed++
				if strings.TrimSpace(reason) == "" {
					problems = append(problems, route+" has an empty audit reason")
				}
			}
		}
		acts := l.excluded[route] == exWrites || l.excluded[route] == exChangingRPC
		switch settled := l.proven[route] || l.exempts(method, pattern); {
		case settled && listed != 0:
			problems = append(problems, route+" is a proven read or an exempt mount, so it needs no audit reason")
		case settled:
		case listed != 1:
			problems = append(problems, route+" may act: put it on exactly one of auditedReads or auditedGets, auditUnrecordedGets and auditUnprovenGets")
		case acts && l.unproven[route] != "":
			problems = append(problems, route+" writes or sends, so it is not merely unproven: audit it, or say in auditUnrecordedGets why not")
		}
	}
	for _, list := range []map[string]string{l.unrecorded, l.unproven} {
		for route := range list {
			if !known[route] {
				problems = append(problems, route+" has an audit reason, but is not a GET route")
			}
		}
	}
	sort.Strings(problems)
	return problems
}

// Every GET is proven to change nothing, audited, or says why it leaves no
// event. So an audited one cannot leave its list unnoticed, and a new one that
// no test can run is looked at.
func TestEveryGetIsAuditedOrSaysWhyNot(t *testing.T) {
	lists := auditGetLists{audited: slices.Concat(auditedReads, auditedGets), unrecorded: auditUnrecordedGets, unproven: auditUnprovenGets,
		proven: readRoutes, excluded: readRouteExclusions, exempts: auditExempts}
	sources := auditRouteSources(t)
	for _, problem := range lists.problems(sources) {
		t.Error(problem)
	}
	// Taking any audited GET off its list is a problem.
	for _, route := range lists.audited {
		without := lists
		without.audited = slices.DeleteFunc(slices.Clone(lists.audited), func(r string) bool { return r == route })
		expectProblem(t, without.problems(sources), route+" may act")
	}

	routes := []string{"GET /proven", "GET /mount/*", "GET /writes", "GET /sends", "GET /unwired", "POST /writes"}
	base := auditGetLists{proven: map[string]bool{"GET /proven": true}, excluded: map[string]string{"GET /writes": exWrites, "GET /sends": exChangingRPC, "GET /unwired": exDependency},
		exempts:    func(_, pattern string) bool { return pattern == "/mount/*" },
		unrecorded: map[string]string{"GET /writes": "why"}, audited: []string{"GET /sends"}, unproven: map[string]string{"GET /unwired": "why"}}
	if problems := base.problems(routes); len(problems) != 0 {
		t.Fatalf("complete lists have problems: %q", problems)
	}
	for want, change := range map[string]func(*auditGetLists){
		"GET /unwired may act":                func(l *auditGetLists) { l.unproven = nil },
		"GET /sends may act":                  func(l *auditGetLists) { l.audited = nil },
		"GET /writes may act":                 func(l *auditGetLists) { l.audited = append(l.audited, "GET /writes") },
		"GET /writes writes or sends":         func(l *auditGetLists) { l.unproven["GET /writes"], l.unrecorded = "why", nil },
		"GET /writes has an empty":            func(l *auditGetLists) { l.unrecorded = map[string]string{"GET /writes": " "} },
		"GET /proven is a proven read":        func(l *auditGetLists) { l.unproven["GET /proven"] = "why" },
		"GET /mount/* is a proven read or an": func(l *auditGetLists) { l.audited = append(l.audited, "GET /mount/*") },
		"GET /gone has an audit reason, but":  func(l *auditGetLists) { l.unproven["GET /gone"] = "why" },
	} {
		lists := base
		lists.audited = slices.Clone(base.audited)
		lists.unproven = map[string]string{"GET /unwired": "why"}
		change(&lists)
		problems := lists.problems(routes)
		expectProblem(t, problems, want)
		if len(problems) != 1 {
			t.Errorf("problems = %q, want only %q", problems, want)
		}
	}
}
