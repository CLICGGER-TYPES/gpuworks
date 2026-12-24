package api

import (
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// deleteRoutesOnTheRule are the delete routes that delete a resource of the
// deletion registry (store/deleters.go), by its name there.
var deleteRoutesOnTheRule = map[string]string{
	"DELETE /api/v1/community/copies/{id}": "community_release",
	"DELETE /api/v1/community/stages/{id}": "community_release",
	"DELETE /api/v1/nodes/{uuid}":          "node",
	"DELETE /api/v1/deployments/{id}":      "deployment",
}

// deleteRoutesNotResources are the delete routes that delete no resource, and
// why. The list is closed: a route that deletes rows is a resource's.
var deleteRoutesNotResources = map[string]string{
	"DELETE /*":                                    "the console's fallback route; it serves files and deletes nothing",
	"DELETE /v1/*":                                 "the inference gateway; the request goes to a deployment",
	"DELETE /serve/*":                              "a deployment's own address on the gateway; the request goes to the deployment",
	"DELETE /api/v1/playground/v1/*":               "the playground's gateway; the request goes to a deployment",
	"DELETE /api/v1/diagnostics/debug-session":     "stops the debug session in memory; no rows",
	"DELETE /api/v1/deployments/{id}/wake-waiting": "withdraws the deployment's waiting wakes; it deletes no resource",
	"DELETE /api/v1/access-address":                "clears the access_address platform setting; it deletes no resource",
}

// deleteRoutesPending are the delete routes whose resource is not in the
// registry yet (ADR 0138, 实施状态). The list only shrinks: its length is the
// budget delete_routes_pending (scripts/arch-constraints.txt).
var deleteRoutesPending = []string{
	"DELETE /api/v1/ai/configs/{id}",
	"DELETE /api/v1/apikeys/{prefix}",
	"DELETE /api/v1/benchmarks/{id}",
	"DELETE /api/v1/deployments/{id}/schedule/{sid}",
	"DELETE /api/v1/image-series/{id}",
	"DELETE /api/v1/images/{id}",
	"DELETE /api/v1/images/{id}/nodes/{uuid}",
	"DELETE /api/v1/inference-templates",
	"DELETE /api/v1/inference-templates/spec",
	"DELETE /api/v1/kube/clusters/{uuid}",
	"DELETE /api/v1/models/{id}",
	"DELETE /api/v1/models/{id}/nodes/{uuid}",
	"DELETE /api/v1/models/{id}/storages/{storage_id}",
	"DELETE /api/v1/networks/{id}",
	"DELETE /api/v1/networks/{id}/attachments/{attachmentID}",
	"DELETE /api/v1/nodes/{uuid}/ssh",
	"DELETE /api/v1/platform-tokens/{id}",
	"DELETE /api/v1/plugins/overrides/{oid}",
	"DELETE /api/v1/plugins/{id}",
	"DELETE /api/v1/priority-classes/{name}",
	"DELETE /api/v1/providers/{id}",
	"DELETE /api/v1/providers/{id}/instances/{externalID}",
	"DELETE /api/v1/pull/credentials/{id}",
	"DELETE /api/v1/pull/proxies/{id}",
	"DELETE /api/v1/pull/registry-credentials/{id}",
	"DELETE /api/v1/pull/source-rules/{id}",
	"DELETE /api/v1/pull/sync-groups/{id}",
	"DELETE /api/v1/slurm/clusters/{uuid}",
	"DELETE /api/v1/storages/{id}",
	"DELETE /api/v1/storages/{id}/cache",
	"DELETE /api/v1/storages/{id}/files",
	"DELETE /api/v1/users/{id}/identities/{identityID}",
	"POST /api/v1/models/batch-delete",
}

// Every delete route of the inventory (each DELETE and each POST
// .../batch-delete) deletes a registered resource through its set function,
// deletes no resource, with the reason, or is pending; a route on none of
// the lists, or on two, or a listed route the inventory lacks, fails (ADR
// 0138 decision 7).
//
//	go test -tags tenantguard -count=1 -run '^TestEveryDeleteRouteIsOnTheRule$' ./internal/server/api/
func TestEveryDeleteRouteIsOnTheRule(t *testing.T) {
	resources := store.DeleteResources()
	routes := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(fullRouteInventory), "\n") {
		key, _, _ := strings.Cut(line, " [")
		if strings.HasPrefix(key, "DELETE ") || (strings.HasPrefix(key, "POST ") && strings.HasSuffix(key, "/batch-delete")) {
			routes[key] = true
		}
	}
	lists := map[string][]string{}
	for route, resource := range deleteRoutesOnTheRule {
		if !slices.Contains(resources, resource) {
			t.Errorf("%s deletes %q, which the registry (store/deleters.go) does not have", route, resource)
		}
		lists[route] = append(lists[route], "on the rule")
	}
	for route, why := range deleteRoutesNotResources {
		if why == "" {
			t.Errorf("%s deletes no resource but gives no reason", route)
		}
		lists[route] = append(lists[route], "not a resource")
	}
	for _, route := range deleteRoutesPending {
		lists[route] = append(lists[route], "pending")
	}
	for route, on := range lists {
		if !routes[route] {
			t.Errorf("%s is listed (%s) but is no delete route of fullRouteInventory", route, strings.Join(on, ", "))
		}
		if len(on) > 1 {
			t.Errorf("%s is on more than one list: %s", route, strings.Join(on, ", "))
		}
	}
	for route := range routes {
		if len(lists[route]) == 0 {
			t.Errorf("delete route %s is on no list: register its resource's deletion in store/deleters.go and add it to deleteRoutesOnTheRule, or say why it deletes no resource", route)
		}
	}
}
