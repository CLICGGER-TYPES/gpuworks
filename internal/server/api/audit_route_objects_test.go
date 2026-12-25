package api

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// auditRoutesWithoutObject are the routes, by the start of their pattern,
// whose path names something no object kind stands for yet: what it is. Their
// refusals are recorded without an object.
var auditRoutesWithoutObject = map[string]string{
	"/api/v1/agent-upgrades/{id}":                    "an upgrade batch",
	"/api/v1/ai/configs/{id}":                        "a model connection of the assistant",
	"/api/v1/auth/mfa/{method}":                      "a second factor of the caller's own account",
	"/api/v1/batches/{id}":                           "a batch",
	"/api/v1/benchmarks/{id}":                        "a benchmark run",
	"/api/v1/community/copies/{id}":                  "a copy of a community template",
	"/api/v1/community/stages/{id}":                  "a staged import",
	"/api/v1/image-series/{id}":                      "an image series",
	"/api/v1/images/versions/{id}":                   "an image version",
	"/api/v1/images/{id}":                            "an image",
	"/api/v1/inference-templates/channels/{channel}": "a template channel",
	"/api/v1/instances/{uuid}":                       "an instance",
	"/api/v1/kube/clusters/{uuid}":                   "a Kubernetes cluster",
	"/api/v1/networks/{id}":                          "a network",
	"/api/v1/plugins/overrides/{oid}":                "an override of a plugin",
	"/api/v1/plugins/{id}":                           "a plugin",
	"/api/v1/providers/{id}":                         "a cloud account",
	"/api/v1/pull/credentials/{id}":                  "a pull credential",
	"/api/v1/pull/proxies/{id}":                      "a pull proxy",
	"/api/v1/pull/registry-credentials/{id}":         "a pull credential, removed",
	"/api/v1/pull/source-rules/{id}":                 "a pull source rule",
	"/api/v1/pull/sync-groups/{id}":                  "a sync group",
	"/api/v1/slurm/clusters/{uuid}":                  "a Slurm cluster",
	"/api/v1/storages/{id}":                          "a storage",
}

// outcomeRoutes are the core routes whose refusals are recorded.
func outcomeRoutes(t *testing.T) [][2]string {
	t.Helper()
	var out [][2]string
	for _, route := range coreInventory(t) {
		if strings.HasPrefix(route[1], "/api/v1/") && auditsOutcome(route[0], route[1]) && !signedOutRoute(route[0], route[1]) {
			out = append(out, route)
		}
	}
	return out
}

// signedOutRoute reports a route that is not behind managementAuth.
func signedOutRoute(method, pattern string) bool {
	return routesWithoutAction[method+" "+pattern] == notManagementAuthenticated
}

// A route whose path names something records what it was refused for, or says
// why it cannot yet.
func TestEveryAuditedRouteNamesItsObject(t *testing.T) {
	used := map[string]bool{}
	for _, route := range outcomeRoutes(t) {
		method, pattern := route[0], route[1]
		if !strings.Contains(pattern, "{") {
			continue
		}
		_, _, named := auditRouteObject(pattern)
		without := ""
		for start := range auditRoutesWithoutObject {
			if pattern == start || strings.HasPrefix(pattern, start+"/") {
				without, used[start] = start, true
			}
		}
		if named == (without != "") {
			t.Errorf("%s %s: in auditRouteObjects %v, in auditRoutesWithoutObject %q, want exactly one", method, pattern, named, without)
		}
	}
	for start := range auditRoutesWithoutObject {
		if !used[start] {
			t.Errorf("auditRoutesWithoutObject names %s, which starts no recorded route", start)
		}
	}
}

// A misspelled key of either table would leave its route without a name or an
// object, and nobody would see it.
func TestAuditRouteTablesNameRegisteredRoutes(t *testing.T) {
	routes := outcomeRoutes(t)
	for route, name := range auditRouteNames {
		method, pattern, _ := strings.Cut(route, " ")
		if !slices.Contains(routes, [2]string{method, pattern}) {
			t.Errorf("auditRouteNames has %s, which is no recorded route", route)
		}
		if _, ok := coreRouteAction(method, pattern); ok || !slices.Contains(auth.AuditOnlyActions(), name) {
			t.Errorf("%s: %q must be an audit-only name of a route without an action", route, name)
		}
	}
	for _, route := range routes {
		_, action := coreRouteAction(route[0], route[1])
		if !action && auditRouteNames[route[0]+" "+route[1]] == "" {
			t.Errorf("%s %s has neither an action nor a name in auditRouteNames, so its refusals are lost", route[0], route[1])
		}
	}
	samples := map[string]string{
		"api_key": "gw-0123456789"[:auth.APIKeyPrefixLen], "deployment": "4", "node": "0123456789abcdef0123456789abcdef", "model": "4",
		"platform_token": "4", "priority_class": "gold", "setting": "network", "tenant": "4", "user": "4",
	}
	for start, kind := range auditRouteObjects {
		if !slices.ContainsFunc(routes, func(route [2]string) bool { return route[1] == start || strings.HasPrefix(route[1], start+"/") }) {
			t.Errorf("auditRouteObjects has %s, which starts no recorded route", start)
		}
		if !strings.HasSuffix(start, "}") {
			t.Errorf("auditRouteObjects has %s, which does not end with a parameter", start)
		}
		if _, ok := store.RequestedAuditObject(kind, samples[kind]); !ok {
			t.Errorf("%s: the store knows no object %q %q", start, kind, samples[kind])
		}
	}
	for _, c := range [][3]string{
		{"/api/v1/models/{id}/nodes/{uuid}/sync", "model", "id"}, {"/api/v1/images/nodes/{uuid}/preview-archive-path", "node", "uuid"},
		{"/api/v1/deployments/{id}/schedule/{sid}", "deployment", "id"}, {"/api/v1/users/{id}", "user", "id"},
		{"/api/v1/images/{id}/nodes/{uuid}", "", ""}, {"/api/v1/users", "", ""},
	} {
		if kind, param, ok := auditRouteObject(c[0]); kind != c[1] || param != c[2] || ok != (c[1] != "") {
			t.Errorf("%s = %q by %q, want %q by %q", c[0], kind, param, c[1], c[2])
		}
	}
	if auditsOutcome(http.MethodGet, "/api/v1/nodes/{uuid}") || auditsOutcome(http.MethodHead, "/api/v1/users") {
		t.Error("a read is recorded")
	}
}
