package api

import (
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"
)

// platformGrowthRoutes is what a server that refuses growth does with every
// write route (every method but GET, HEAD and OPTIONS) and with the GETs
// that hand out what brings a machine in (ADR 0131 decision 6): growth is
// refused, judged is decided on its body or by its handler against what is
// stored, served is answered as on an unlimited server. Refusing growth
// serves what it does not name, so a new write route appears in
// TestEveryWriteRouteHasAGrowthAnswer as a difference from this list.
// Before adding it, decide whether it grows the server (adds a node, a
// deployment, a replica or a card, or places instances anew); one that does
// goes into platformGrowthWrites as well.
const platformGrowthRoutes = `
growth GET /api/v1/kube/clusters/{uuid}/manifest
growth GET /api/v1/slurm/clusters/{uuid}/script
growth GET /api/v1/slurm/clusters/{uuid}/setup
growth GET /install.sh
growth GET /kube/manifest.yaml
growth GET /slurm/setup.sh
growth POST /api/v1/deployments
growth POST /api/v1/deployments/{id}/clone
growth POST /api/v1/deployments/{id}/restart
growth POST /api/v1/deployments/{id}/start
growth POST /api/v1/deployments/{id}/units/retry
growth POST /api/v1/instances/{uuid}/restart
growth POST /api/v1/kube/clusters
growth POST /api/v1/kube/clusters/{uuid}/apply
growth POST /api/v1/nodes
growth POST /api/v1/nodes/install
growth POST /api/v1/nodes/{uuid}/evict
growth POST /api/v1/providers/{id}/install
growth POST /api/v1/providers/{id}/instances
growth POST /api/v1/providers/{id}/instances/{externalID}/resize
growth POST /api/v1/slurm/clusters
judged POST /api/v1/slurm/clusters/{uuid}/apply
judged PUT /api/v1/deployments/{id}
judged PUT /api/v1/deployments/{id}/pd
judged PUT /api/v1/deployments/{id}/replicas
judged PUT /api/v1/nodes/{uuid}/gpus/scheduling
judged PUT /api/v1/nodes/{uuid}/scheduling
served CONNECT /*
served CONNECT /api/v1/playground/v1/*
served CONNECT /serve/*
served CONNECT /v1/*
served DELETE /*
served DELETE /api/v1/access-address
served DELETE /api/v1/ai/configs/{id}
served DELETE /api/v1/apikeys/{prefix}
served DELETE /api/v1/benchmarks/{id}
served DELETE /api/v1/community/copies/{id}
served DELETE /api/v1/community/stages/{id}
served DELETE /api/v1/deployments/{id}
served DELETE /api/v1/deployments/{id}/schedule/{sid}
served DELETE /api/v1/deployments/{id}/wake-waiting
served DELETE /api/v1/diagnostics/debug-session
served DELETE /api/v1/image-series/{id}
served DELETE /api/v1/images/{id}
served DELETE /api/v1/images/{id}/nodes/{uuid}
served DELETE /api/v1/inference-templates
served DELETE /api/v1/inference-templates/spec
served DELETE /api/v1/kube/clusters/{uuid}
served DELETE /api/v1/models/{id}
served DELETE /api/v1/models/{id}/nodes/{uuid}
served DELETE /api/v1/models/{id}/storages/{storage_id}
served DELETE /api/v1/networks/{id}
served DELETE /api/v1/networks/{id}/attachments/{attachmentID}
served DELETE /api/v1/nodes/{uuid}
served DELETE /api/v1/nodes/{uuid}/ssh
served DELETE /api/v1/platform-tokens/{id}
served DELETE /api/v1/playground/v1/*
served DELETE /api/v1/plugins/overrides/{oid}
served DELETE /api/v1/plugins/{id}
served DELETE /api/v1/priority-classes/{name}
served DELETE /api/v1/providers/{id}
served DELETE /api/v1/providers/{id}/instances/{externalID}
served DELETE /api/v1/pull/credentials/{id}
served DELETE /api/v1/pull/proxies/{id}
served DELETE /api/v1/pull/registry-credentials/{id}
served DELETE /api/v1/pull/source-rules/{id}
served DELETE /api/v1/pull/sync-groups/{id}
served DELETE /api/v1/slurm/clusters/{uuid}
served DELETE /api/v1/storages/{id}
served DELETE /api/v1/storages/{id}/cache
served DELETE /api/v1/storages/{id}/files
served DELETE /api/v1/users/{id}/identities/{identityID}
served DELETE /serve/*
served DELETE /v1/*
served PATCH /*
served PATCH /api/v1/ai/configs/{id}
served PATCH /api/v1/branding
served PATCH /api/v1/images/versions/{id}
served PATCH /api/v1/images/{id}
served PATCH /api/v1/models/{id}
served PATCH /api/v1/models/{id}/inference-config
served PATCH /api/v1/nodes/management-roles
served PATCH /api/v1/nodes/{uuid}/accelerator
served PATCH /api/v1/nodes/{uuid}/name
served PATCH /api/v1/nodes/{uuid}/runtime
served PATCH /api/v1/playground/v1/*
served PATCH /api/v1/security/settings
served PATCH /api/v1/storages/settings
served PATCH /api/v1/storages/{id}
served PATCH /api/v1/storages/{id}/node-overrides
served PATCH /api/v1/tenants/{id}
served PATCH /serve/*
served PATCH /v1/*
served POST /*
served POST /api/v1/access-address/check
served POST /api/v1/access-address/retry
served POST /api/v1/agent-upgrades
served POST /api/v1/agent-upgrades/preview
served POST /api/v1/agent-upgrades/{id}/continue-preview
served POST /api/v1/agent-upgrades/{id}/items/{uuid}/release
served POST /api/v1/agent-upgrades/{id}/stop
served POST /api/v1/ai/ask
served POST /api/v1/ai/configs
served POST /api/v1/ai/configs/test
served POST /api/v1/apikeys
served POST /api/v1/auth/activity
served POST /api/v1/auth/login
served POST /api/v1/auth/login/mfa
served POST /api/v1/auth/logout
served POST /api/v1/auth/mfa/totp
served POST /api/v1/auth/mfa/totp/enrollment
served POST /api/v1/auth/mfa/{method}/remove
served POST /api/v1/auth/password
served POST /api/v1/batches
served POST /api/v1/batches/{id}/cancel
served POST /api/v1/benchmarks
served POST /api/v1/benchmarks/datasets/import
served POST /api/v1/benchmarks/models
served POST /api/v1/benchmarks/probe
served POST /api/v1/benchmarks/tokenizers/import
served POST /api/v1/benchmarks/{id}/cancel
served POST /api/v1/community/copies/{id}/clone
served POST /api/v1/community/imports
served POST /api/v1/community/imports/preview
served POST /api/v1/community/imports/resolve-link
served POST /api/v1/deployments/preflight
served POST /api/v1/deployments/{id}/catalog-template
served POST /api/v1/deployments/{id}/image-sources/refresh
served POST /api/v1/deployments/{id}/schedule
served POST /api/v1/deployments/{id}/sleep
served POST /api/v1/deployments/{id}/stop
served POST /api/v1/deployments/{id}/units/suggest
served POST /api/v1/deployments/{id}/wake
served POST /api/v1/deployments/{id}/wake-on-request
served POST /api/v1/diagnostics/bundles
served POST /api/v1/diagnostics/debug-session
served POST /api/v1/evaluate
served POST /api/v1/experience/password
served POST /api/v1/experience/reset
served POST /api/v1/images/import
served POST /api/v1/images/nodes/{uuid}/preview-archive-path
served POST /api/v1/images/nodes/{uuid}/runtime-images/inspect
served POST /api/v1/images/preview-archive-url
served POST /api/v1/images/sync
served POST /api/v1/images/{id}/nodes/{uuid}/cancel
served POST /api/v1/images/{id}/nodes/{uuid}/inspect
served POST /api/v1/images/{id}/nodes/{uuid}/sync
served POST /api/v1/images/{id}/nodes/{uuid}/sync/probe
served POST /api/v1/images/{id}/nodes/{uuid}/sync/retry
served POST /api/v1/inference-templates/channels/{channel}
served POST /api/v1/inference-templates/clone
served POST /api/v1/inference-templates/evaluate
served POST /api/v1/inference-templates/import
served POST /api/v1/inference-templates/official
served POST /api/v1/inference-templates/sync
served POST /api/v1/instances/{uuid}/sleep
served POST /api/v1/instances/{uuid}/wake
served POST /api/v1/kube/clusters/{uuid}/remove
served POST /api/v1/kube/clusters/{uuid}/revoke
served POST /api/v1/kube/conflict
served POST /api/v1/kube/enroll
served POST /api/v1/kube/precheck
served POST /api/v1/mcp
served POST /api/v1/models
served POST /api/v1/models/batch-delete
served POST /api/v1/models/local
served POST /api/v1/models/local/preview
served POST /api/v1/models/preview-url
served POST /api/v1/models/quick-register
served POST /api/v1/models/register-url
served POST /api/v1/models/{id}/copy
served POST /api/v1/models/{id}/download
served POST /api/v1/models/{id}/download/cancel
served POST /api/v1/models/{id}/metadata/refresh
served POST /api/v1/models/{id}/nodes/{uuid}/cache/retry
served POST /api/v1/models/{id}/nodes/{uuid}/sync
served POST /api/v1/models/{id}/nodes/{uuid}/sync/cancel
served POST /api/v1/models/{id}/nodes/{uuid}/sync/probe
served POST /api/v1/models/{id}/register-path
served POST /api/v1/networks
served POST /api/v1/networks/{id}/attachments
served POST /api/v1/networks/{id}/attachments/batch
served POST /api/v1/networks/{id}/hcas
served POST /api/v1/networks/{id}/tests
served POST /api/v1/networks/{id}/tests/estimate
served POST /api/v1/nodes/precheck
served POST /api/v1/nodes/{uuid}/connection-diagnostics
served POST /api/v1/nodes/{uuid}/doctor
served POST /api/v1/nodes/{uuid}/gpus/recheck
served POST /api/v1/nodes/{uuid}/recovery/probe
served POST /api/v1/nodes/{uuid}/runtime/restart
served POST /api/v1/nodes/{uuid}/token/regenerate
served POST /api/v1/nodes/{uuid}/upgrade
served POST /api/v1/notices/read
served POST /api/v1/platform-tokens
served POST /api/v1/playground/v1/*
served POST /api/v1/plugins/install
served POST /api/v1/plugins/overrides
served POST /api/v1/plugins/{id}/disable
served POST /api/v1/plugins/{id}/enable
served POST /api/v1/plugins/{id}/restart
served POST /api/v1/plugins/{id}/rollback
served POST /api/v1/plugins/{id}/upgrade
served POST /api/v1/priority-classes
served POST /api/v1/providers
served POST /api/v1/providers/test
served POST /api/v1/providers/{id}/instances/{externalID}/power
served POST /api/v1/providers/{id}/sync
served POST /api/v1/providers/{id}/test
served POST /api/v1/pull/credentials
served POST /api/v1/pull/credentials/{id}/test
served POST /api/v1/pull/proxies
served POST /api/v1/pull/registry-credentials
served POST /api/v1/pull/registry-credentials/{id}/test
served POST /api/v1/pull/source-rules
served POST /api/v1/pull/source-rules/test
served POST /api/v1/pull/sync-groups
served POST /api/v1/server/outbound-policy/check
served POST /api/v1/server/restart
served POST /api/v1/slurm/clusters/{uuid}/remove
served POST /api/v1/slurm/clusters/{uuid}/revoke
served POST /api/v1/slurm/enroll
served POST /api/v1/slurm/gpu-nodes
served POST /api/v1/ssh-key/rotate
served POST /api/v1/storages
served POST /api/v1/storages/probe
served POST /api/v1/storages/{id}/cache/reconcile
served POST /api/v1/storages/{id}/files/mkdir
served POST /api/v1/storages/{id}/files/rename
served POST /api/v1/storages/{id}/import
served POST /api/v1/storages/{id}/remount
served POST /api/v1/storages/{id}/scan
served POST /api/v1/telemetry/export/test
served POST /api/v1/tenants
served POST /api/v1/tenants/{id}/disable
served POST /api/v1/tenants/{id}/enable
served POST /api/v1/updates/prefetch
served POST /api/v1/updates/server
served POST /api/v1/updates/server/upload
served POST /api/v1/users
served POST /api/v1/users/{id}/disable
served POST /api/v1/users/{id}/enable
served POST /api/v1/users/{id}/grant-admin
served POST /api/v1/users/{id}/identities
served POST /api/v1/users/{id}/lock
served POST /api/v1/users/{id}/mfa/reset
served POST /api/v1/users/{id}/password
served POST /api/v1/users/{id}/revoke-admin
served POST /api/v1/users/{id}/revoke-api-keys
served POST /api/v1/users/{id}/unlock
served POST /api/v1/x/sample/things
served POST /serve/*
served POST /v1/*
served PUT /*
served PUT /api/v1/access-address
served PUT /api/v1/apikeys/{prefix}/priority
served PUT /api/v1/apikeys/{prefix}/scope
served PUT /api/v1/auth/display-name
served PUT /api/v1/data-retention
served PUT /api/v1/deployments/{id}/dgpu
served PUT /api/v1/deployments/{id}/health-check
served PUT /api/v1/deployments/{id}/node-replacement
served PUT /api/v1/deployments/{id}/placement-mode
served PUT /api/v1/deployments/{id}/requirements
served PUT /api/v1/deployments/{id}/routing
served PUT /api/v1/deployments/{id}/schedule/{sid}
served PUT /api/v1/deployments/{id}/tokenize
served PUT /api/v1/deployments/{id}/yield-policy
served PUT /api/v1/experience/enabled
served PUT /api/v1/kube/clusters/{uuid}
served PUT /api/v1/kube/clusters/{uuid}/pools
served PUT /api/v1/mcp/settings
served PUT /api/v1/networks/{id}
served PUT /api/v1/networks/{id}/attachments/{attachmentID}
served PUT /api/v1/networks/{id}/attachments/{attachmentID}/label
served PUT /api/v1/nodes/{uuid}/labels
served PUT /api/v1/nodes/{uuid}/management-roles
served PUT /api/v1/nodes/{uuid}/network
served PUT /api/v1/nodes/{uuid}/server-dial-address
served PUT /api/v1/nodes/{uuid}/server-url
served PUT /api/v1/nodes/{uuid}/ssh
served PUT /api/v1/playground/v1/*
served PUT /api/v1/priority-classes/{name}
served PUT /api/v1/priority-classes/{name}/default
served PUT /api/v1/providers/{id}
served PUT /api/v1/pull/credentials/{id}
served PUT /api/v1/pull/proxies/order
served PUT /api/v1/pull/proxies/{id}
served PUT /api/v1/pull/registry-credentials/{id}
served PUT /api/v1/pull/source-rules/order
served PUT /api/v1/pull/source-rules/{id}
served PUT /api/v1/pull/sync-groups/{id}
served PUT /api/v1/server/listen
served PUT /api/v1/server/outbound-policy
served PUT /api/v1/server/template-repository
served PUT /api/v1/settings/{key}
served PUT /api/v1/slurm/clusters/{uuid}
served PUT /api/v1/ssh-key
served PUT /api/v1/storages/{id}/files/upload
served PUT /api/v1/telemetry/export
served PUT /api/v1/updates/auto-check
served PUT /api/v1/updates/channel
served PUT /api/v1/usage-report/enabled
served PUT /api/v1/users/{id}/display-name
served PUT /serve/*
served PUT /v1/*
served QUERY /*
served QUERY /api/v1/playground/v1/*
served QUERY /serve/*
served QUERY /v1/*
served TRACE /*
served TRACE /api/v1/playground/v1/*
served TRACE /serve/*
served TRACE /v1/*
`

// TestEveryWriteRouteHasAGrowthAnswer pins platformGrowthRoutes.
//
//	go test ./internal/server/api -run '^TestEveryWriteRouteHasAGrowthAnswer$' -count=1
func TestEveryWriteRouteHasAGrowthAnswer(t *testing.T) {
	var got []string
	for _, route := range inventoryRoutes(t, fullRouter()) {
		method, pattern := route[0], route[1]
		key := method + " " + pattern
		judge, growth := platformGrowthWrites[key]
		switch method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			if !growth {
				continue
			}
		}
		answer := "served"
		if growth {
			answer = "growth"
			if judge != growthAlways {
				answer = "judged"
			}
		}
		got = append(got, answer+" "+key)
	}
	sort.Strings(got)
	got = slices.Compact(got)
	want := strings.Split(strings.TrimSpace(platformGrowthRoutes), "\n")
	if !slices.Equal(got, want) {
		t.Fatalf("what a server that refuses growth does changed; update platform_limit_growth_routes_test.go deliberately\ngot:\n%s", strings.Join(got, "\n"))
	}
}
