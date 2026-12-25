package api

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

// TestRouterInventory guards the registration surface separately from handler
// tests. A handler can have excellent unit coverage while accidentally being
// omitted from Router or mounted under the wrong method/path.
func TestRouterInventoryMatchesCompleteContract(t *testing.T) {
	d := Deps{}
	withEveryCoreMount(&d)
	routes, err := RouteInventory(Router(d))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Split(strings.TrimSpace(fullRouteInventory), "\n")
	if !slices.Equal(routes, want) {
		t.Fatalf("router inventory changed; update the contract deliberately\ngot:\n%s\nwant:\n%s", strings.Join(routes, "\n"), strings.Join(want, "\n"))
	}
}

func TestRouterRejectsUnknownPathAndUnsupportedMethod(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	for _, tc := range []struct {
		name   string
		method string
		path   string
		want   int
	}{
		{name: "unknown path", method: http.MethodGet, path: "/api/v1/does-not-exist", want: http.StatusNotFound},
		{name: "unsupported method", method: http.MethodTrace, path: "/api/v1/nodes", want: http.StatusMethodNotAllowed},
		{name: "community browse unsupported method", method: http.MethodTrace, path: "/api/v1/images/community/browse", want: http.StatusMethodNotAllowed},
		{name: "model copy unsupported method", method: http.MethodTrace, path: "/api/v1/models/1/copy", want: http.StatusMethodNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, token := range []string{"", rig.session} {
				want := tc.want
				if token == "" {
					want = http.StatusUnauthorized
				}
				recorder := rig.do(token, tc.method, tc.path, "")
				if recorder.Code != want {
					t.Fatalf("authenticated=%t %s %s status=%d body=%s, want %d", token != "", tc.method, tc.path, recorder.Code, recorder.Body.String(), want)
				}
			}
		})
	}
}

func TestAPIKeyCreationRouteRequiresAuthenticationAndPost(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	for _, tc := range []struct {
		method, path, token string
		status              int
	}{
		{http.MethodPost, "/api/v1/apikeys", "", http.StatusUnauthorized},
		{http.MethodDelete, "/api/v1/apikeys/gw-000000000", "", http.StatusUnauthorized},
		{http.MethodPost, "/api/v1/apikeys/gw-000000000", rig.session, http.StatusMethodNotAllowed},
		{http.MethodDelete, "/api/v1/apikeys/gw-000000000", rig.session, http.StatusNotFound},
		{http.MethodPatch, "/api/v1/apikeys", rig.session, http.StatusMethodNotAllowed},
		{http.MethodPost, "/api/v1/apikeys/not-a-route/unknown", rig.session, http.StatusNotFound},
		{http.MethodPut, "/api/v1/apikeys/gw-x/scope", "", http.StatusUnauthorized},
		{http.MethodPost, "/api/v1/apikeys/gw-x/scope", rig.session, http.StatusMethodNotAllowed},
	} {
		if rec := rig.do(tc.token, tc.method, tc.path, `{"name":"client"}`); rec.Code != tc.status {
			t.Errorf("%s %s: %d, want %d", tc.method, tc.path, rec.Code, tc.status)
		}
	}
}

const fullRouteInventory = `
CONNECT /*
CONNECT /api/v1/playground/v1/* [action=playground.use]
CONNECT /serve/*
CONNECT /v1/*
DELETE /*
DELETE /api/v1/access-address [action=server.configure]
DELETE /api/v1/ai/configs/{id} [action=ai.configure]
DELETE /api/v1/apikeys/{prefix} [action=apikeys.manage]
DELETE /api/v1/benchmarks/{id} [action=benchmarks.delete]
DELETE /api/v1/community/copies/{id} [action=templates.manage]
DELETE /api/v1/community/stages/{id} [action=templates.manage]
DELETE /api/v1/deployments/{id} [action=deployments.delete]
DELETE /api/v1/deployments/{id}/schedule/{sid} [action=deployments.update]
DELETE /api/v1/deployments/{id}/wake-waiting [action=deployments.operate]
DELETE /api/v1/diagnostics/debug-session [action=diagnostics.manage]
DELETE /api/v1/image-series/{id} [action=images.manage]
DELETE /api/v1/images/{id} [action=images.manage]
DELETE /api/v1/images/{id}/nodes/{uuid} [action=images.manage]
DELETE /api/v1/inference-templates [action=templates.manage]
DELETE /api/v1/inference-templates/spec [action=templates.manage]
DELETE /api/v1/kube/clusters/{uuid} [action=clusters.manage]
DELETE /api/v1/models/{id} [action=models.delete]
DELETE /api/v1/models/{id}/nodes/{uuid} [action=models.delete]
DELETE /api/v1/models/{id}/storages/{storage_id} [action=models.delete]
DELETE /api/v1/networks/{id} [action=networks.manage]
DELETE /api/v1/networks/{id}/attachments/{attachmentID} [action=networks.manage]
DELETE /api/v1/nodes/{uuid} [action=nodes.delete]
DELETE /api/v1/nodes/{uuid}/ssh [action=nodes.access]
DELETE /api/v1/platform-tokens/{id} [action=platform_tokens.manage]
DELETE /api/v1/playground/v1/* [action=playground.use]
DELETE /api/v1/plugins/overrides/{oid} [action=plugins.manage]
DELETE /api/v1/plugins/{id} [action=plugins.manage]
DELETE /api/v1/priority-classes/{name} [action=priority_classes.manage]
DELETE /api/v1/providers/{id} [action=providers.manage]
DELETE /api/v1/providers/{id}/instances/{externalID} [action=providers.instances]
DELETE /api/v1/pull/credentials/{id} [action=pull_credentials.manage]
DELETE /api/v1/pull/proxies/{id} [action=pull.manage]
DELETE /api/v1/pull/registry-credentials/{id} [action=pull_credentials.manage]
DELETE /api/v1/pull/source-rules/{id} [action=pull.manage]
DELETE /api/v1/pull/sync-groups/{id} [action=pull.manage]
DELETE /api/v1/slurm/clusters/{uuid} [action=clusters.manage]
DELETE /api/v1/storages/{id} [action=storages.manage]
DELETE /api/v1/storages/{id}/cache [action=storages.manage]
DELETE /api/v1/storages/{id}/files [action=storages.files]
DELETE /api/v1/users/{id}/identities/{identityID} [action=users.manage]
DELETE /serve/*
DELETE /v1/*
GET /*
GET /api/v1/accelerator-vendors
GET /api/v1/access-address [action=server.configure]
GET /api/v1/agent-upgrades [action=agent_upgrades.read]
GET /api/v1/agent-upgrades/summary [action=agent_upgrades.read]
GET /api/v1/agent-upgrades/{id} [action=agent_upgrades.read]
GET /api/v1/agent-upgrades/{id}/items [action=agent_upgrades.read]
GET /api/v1/agent/connect
GET /api/v1/agent/rejects [action=nodes.read]
GET /api/v1/agent/upgrade-errors [action=agent_upgrades.read]
GET /api/v1/ai/available [action=ai.ask]
GET /api/v1/ai/configs [action=ai.configure]
GET /api/v1/ai/instances/{uuid}/findings [action=ai.ask]
GET /api/v1/ai/models/{id}/fit [action=ai.ask]
GET /api/v1/ai/presets [action=ai.configure]
GET /api/v1/analytics/gpu-time [action=usage.read]
GET /api/v1/analytics/gpus [action=fleet.read]
GET /api/v1/analytics/key-usage [action=usage.read_keys]
GET /api/v1/analytics/quality [action=usage.read]
GET /api/v1/analytics/usage [action=usage.read]
GET /api/v1/apikeys [action=apikeys.read]
GET /api/v1/auth/complete
GET /api/v1/auth/me
GET /api/v1/auth/mfa
GET /api/v1/auth/sign-in-options
GET /api/v1/auth/sign-in/start
GET /api/v1/batches [action=batches.read]
GET /api/v1/batches/dictionary [action=batches.read]
GET /api/v1/batches/{id} [action=batches.read]
GET /api/v1/batches/{id}/files/{kind} [action=batches.read]
GET /api/v1/benchmarks [action=benchmarks.read]
GET /api/v1/benchmarks/meta [action=benchmarks.read]
GET /api/v1/benchmarks/{id} [action=benchmarks.read]
GET /api/v1/benchmarks/{id}/curve [action=benchmarks.read]
GET /api/v1/benchmarks/{id}/points/{seq}/detail [action=benchmarks.read]
GET /api/v1/benchmarks/{id}/points/{seq}/timeline [action=benchmarks.read]
GET /api/v1/benchmarks/{id}/report [action=benchmarks.read]
GET /api/v1/branding
GET /api/v1/community/copies [action=templates.read]
GET /api/v1/community/plans [action=templates.read]
GET /api/v1/community/plans/{plan_id} [action=templates.read]
GET /api/v1/console/manifest
GET /api/v1/dashboard/attention [action=fleet.read]
GET /api/v1/dashboard/summary [action=fleet.read]
GET /api/v1/data-retention [action=settings.read]
GET /api/v1/data-retention/status [action=settings.read]
GET /api/v1/deployments [action=deployments.read]
GET /api/v1/deployments/{id} [action=deployments.read]
GET /api/v1/deployments/{id}/candidates [action=deployments.read]
GET /api/v1/deployments/{id}/draft [action=deployments.update]
GET /api/v1/deployments/{id}/events [action=deployments.read]
GET /api/v1/deployments/{id}/example [action=deployments.read]
GET /api/v1/deployments/{id}/schedule [action=deployments.read]
GET /api/v1/dgpus [action=fleet.read]
GET /api/v1/diagnostics/bundles [action=diagnostics.manage]
GET /api/v1/diagnostics/bundles/{id} [action=diagnostics.manage]
GET /api/v1/diagnostics/bundles/{id}/download [action=diagnostics.manage]
GET /api/v1/diagnostics/debug-session [action=diagnostics.manage]
GET /api/v1/engines
GET /api/v1/entry-proof
GET /api/v1/events
GET /api/v1/experience [action=server.configure]
GET /api/v1/gpus [action=fleet.read]
GET /api/v1/healthz
GET /api/v1/images [action=images.read]
GET /api/v1/images/community/browse [action=images.read]
GET /api/v1/images/community/repos [action=images.read]
GET /api/v1/images/engines [action=images.read]
GET /api/v1/images/nodes/{uuid}/runtime-images [action=images.manage]
GET /api/v1/images/versions [action=images.read]
GET /api/v1/images/{id} [action=images.read]
GET /api/v1/inference-templates [action=templates.read]
GET /api/v1/inference-templates/channels [action=templates.read]
GET /api/v1/inference-templates/channels/{channel} [action=templates.read]
GET /api/v1/inference-templates/channels/{channel}/spec [action=templates.read]
GET /api/v1/inference-templates/chips [action=templates.read]
GET /api/v1/inference-templates/chips/resolve [action=templates.read]
GET /api/v1/inference-templates/export [action=templates.manage]
GET /api/v1/inference-templates/export/{digest} [action=templates.manage]
GET /api/v1/inference-templates/index [action=templates.read]
GET /api/v1/inference-templates/model/* [action=templates.read]
GET /api/v1/inference-templates/my-chips [action=templates.read]
GET /api/v1/inference-templates/organizations [action=templates.read]
GET /api/v1/inference-templates/schema [action=templates.read]
GET /api/v1/inference-templates/summary [action=templates.read]
GET /api/v1/inference-templates/weight-models [action=templates.read]
GET /api/v1/inference-templates/weight-source-probe [action=templates.read]
GET /api/v1/inference-templates/yaml [action=templates.read]
GET /api/v1/instances [action=instances.read]
GET /api/v1/instances/{uuid} [action=instances.read]
GET /api/v1/instances/{uuid}/events [action=instances.read]
GET /api/v1/instances/{uuid}/launch-facts [action=instances.read]
GET /api/v1/instances/{uuid}/logs [action=logs.read]
GET /api/v1/kube/clusters [action=clusters.read]
GET /api/v1/kube/clusters/{uuid}/manifest [action=clusters.manage]
GET /api/v1/kube/clusters/{uuid}/rollout [action=clusters.manage]
GET /api/v1/kube/defaults [action=clusters.read]
GET /api/v1/limits [action=limits.read]
GET /api/v1/logs/context [action=logs.read]
GET /api/v1/logs/histogram [action=logs.read]
GET /api/v1/logs/search [action=logs.read]
GET /api/v1/mcp/status [action=mcp.call]
GET /api/v1/metrics/plugins [action=plugins.read]
GET /api/v1/metrics/query [action=fleet.read]
GET /api/v1/models [action=models.read]
GET /api/v1/models/catalog [action=models.read]
GET /api/v1/models/presence [action=models.read]
GET /api/v1/models/{id} [action=models.read]
GET /api/v1/models/{id}/logo [action=models.read]
GET /api/v1/monitor/deployments/{id} [action=monitor.read]
GET /api/v1/monitor/deployments/{id}/latency [action=monitor.read]
GET /api/v1/monitor/deployments/{id}/requests [action=monitor.read]
GET /api/v1/monitor/deployments/{id}/signals [action=monitor.read]
GET /api/v1/monitor/distributions [action=monitor.read]
GET /api/v1/monitor/metrics [action=monitor.read]
GET /api/v1/monitor/overview [action=fleet.read]
GET /api/v1/monitor/requests/lookup [action=monitor.read]
GET /api/v1/monitor/series [action=monitor.read]
GET /api/v1/networks [action=networks.read]
GET /api/v1/networks/{id} [action=networks.read]
GET /api/v1/networks/{id}/search [action=networks.read]
GET /api/v1/nodes [action=nodes.read]
GET /api/v1/nodes/facets [action=nodes.read]
GET /api/v1/nodes/{uuid} [action=nodes.read]
GET /api/v1/nodes/{uuid}/fs [action=nodes.read]
GET /api/v1/nodes/{uuid}/health-checks [action=nodes.read]
GET /api/v1/nodes/{uuid}/health-checks/detail [action=nodes.read]
GET /api/v1/nodes/{uuid}/health-records [action=nodes.read]
GET /api/v1/nodes/{uuid}/network [action=nodes.read]
GET /api/v1/nodes/{uuid}/networks [action=networks.read]
GET /api/v1/nodes/{uuid}/pull-proxy [action=pull.read]
GET /api/v1/nodes/{uuid}/replicas [action=nodes.read]
GET /api/v1/nodes/{uuid}/ssh [action=nodes.read]
GET /api/v1/nodes/{uuid}/terminal [action=nodes.terminal]
GET /api/v1/nodes/{uuid}/terminal/settings [action=nodes.terminal]
GET /api/v1/notices
GET /api/v1/peer-transfers [action=fleet.read]
GET /api/v1/platform-tokens [action=platform_tokens.manage]
GET /api/v1/playground/models [action=playground.use]
GET /api/v1/playground/openapi.json [action=playground.use]
GET /api/v1/playground/v1/* [action=playground.use]
GET /api/v1/plugins [action=plugins.read]
GET /api/v1/plugins/catalog [action=plugins.read]
GET /api/v1/plugins/overrides [action=plugins.read]
GET /api/v1/plugins/{id}/impact [action=plugins.read]
GET /api/v1/plugins/{id}/logs [action=plugins.read]
GET /api/v1/plugins/{id}/state [action=plugins.read]
GET /api/v1/priority-classes [action=priority_classes.read]
GET /api/v1/providers [action=providers.read]
GET /api/v1/providers/kinds [action=providers.read]
GET /api/v1/providers/{id} [action=providers.read]
GET /api/v1/providers/{id}/clusters [action=providers.read]
GET /api/v1/providers/{id}/hpc-clusters [action=providers.read]
GET /api/v1/providers/{id}/instances [action=providers.read]
GET /api/v1/pull/credentials [action=pull_credentials.manage]
GET /api/v1/pull/metadata-sources [action=pull.read]
GET /api/v1/pull/proxies [action=pull.read]
GET /api/v1/pull/registry-credentials [action=pull_credentials.manage]
GET /api/v1/pull/source-rules [action=pull.read]
GET /api/v1/pull/sync-groups [action=pull.read]
GET /api/v1/readyz
GET /api/v1/routing-policies [action=deployments.read]
GET /api/v1/scheduling/activity [action=fleet.read]
GET /api/v1/scheduling/board [action=fleet.read]
GET /api/v1/scheduling/history [action=fleet.read]
GET /api/v1/scheduling/overview [action=fleet.read]
GET /api/v1/scheduling/timeline [action=fleet.read]
GET /api/v1/scheduling/yield-policies [action=deployments.read]
GET /api/v1/security/settings [action=settings.read]
GET /api/v1/server/listen [action=server.configure]
GET /api/v1/server/outbound-policy [action=server.configure]
GET /api/v1/server/template-repository [action=server.configure]
GET /api/v1/settings [action=settings.read]
GET /api/v1/slurm/clusters [action=clusters.read]
GET /api/v1/slurm/clusters/{uuid}/script [action=clusters.manage]
GET /api/v1/slurm/clusters/{uuid}/setup [action=clusters.manage]
GET /api/v1/slurm/defaults [action=clusters.read]
GET /api/v1/ssh-key [action=nodes.read]
GET /api/v1/storages [action=storages.read]
GET /api/v1/storages/settings [action=storages.read]
GET /api/v1/storages/usage [action=storages.read]
GET /api/v1/storages/{id} [action=storages.read]
GET /api/v1/storages/{id}/control-planes [action=storages.read]
GET /api/v1/storages/{id}/files [action=storages.files]
GET /api/v1/storages/{id}/files/download [action=storages.files]
GET /api/v1/storages/{id}/model-files [action=storages.read]
GET /api/v1/telemetry/export [action=settings.read]
GET /api/v1/tenants [action=tenants.manage]
GET /api/v1/tenants/{id} [action=tenants.manage]
GET /api/v1/terminal/sessions [action=nodes.terminal]
GET /api/v1/updates [action=server.upgrade]
GET /api/v1/updates/server/result [action=server.upgrade]
GET /api/v1/updates/server/versions [action=server.upgrade]
GET /api/v1/usage-report [action=server.configure]
GET /api/v1/usage-report/preview [action=server.configure]
GET /api/v1/users [action=users.read]
GET /api/v1/users/{id}/identities [action=users.read]
GET /healthz
GET /install.sh
GET /kube/check.sh
GET /kube/manifest.yaml
GET /serve/*
GET /slurm/check.sh
GET /slurm/setup.sh
GET /slurm/token-status
GET /v1/*
HEAD /*
HEAD /api/v1/playground/v1/* [action=playground.use]
HEAD /serve/*
HEAD /v1/*
OPTIONS /*
OPTIONS /api/v1/playground/v1/* [action=playground.use]
OPTIONS /serve/*
OPTIONS /v1/*
PATCH /*
PATCH /api/v1/ai/configs/{id} [action=ai.configure]
PATCH /api/v1/branding [action=settings.manage]
PATCH /api/v1/images/versions/{id} [action=images.manage]
PATCH /api/v1/images/{id} [action=images.manage]
PATCH /api/v1/models/{id} [action=models.update]
PATCH /api/v1/models/{id}/inference-config [action=models.update]
PATCH /api/v1/nodes/management-roles [action=networks.manage]
PATCH /api/v1/nodes/{uuid}/accelerator [action=nodes.update]
PATCH /api/v1/nodes/{uuid}/name [action=nodes.update]
PATCH /api/v1/nodes/{uuid}/runtime [action=nodes.update]
PATCH /api/v1/playground/v1/* [action=playground.use]
PATCH /api/v1/security/settings [action=settings.manage]
PATCH /api/v1/storages/settings [action=storages.manage]
PATCH /api/v1/storages/{id} [action=storages.manage]
PATCH /api/v1/storages/{id}/node-overrides [action=storages.manage]
PATCH /api/v1/tenants/{id} [action=tenants.manage]
PATCH /serve/*
PATCH /v1/*
POST /*
POST /api/v1/access-address/check [action=server.configure]
POST /api/v1/access-address/retry [action=server.configure]
POST /api/v1/agent-upgrades [action=agent_upgrades.manage]
POST /api/v1/agent-upgrades/preview [action=agent_upgrades.manage]
POST /api/v1/agent-upgrades/{id}/continue-preview [action=agent_upgrades.manage]
POST /api/v1/agent-upgrades/{id}/items/{uuid}/release [action=agent_upgrades.manage]
POST /api/v1/agent-upgrades/{id}/stop [action=agent_upgrades.manage]
POST /api/v1/ai/ask [action=ai.ask]
POST /api/v1/ai/configs [action=ai.configure]
POST /api/v1/ai/configs/test [action=ai.configure]
POST /api/v1/apikeys [action=apikeys.manage]
POST /api/v1/auth/activity
POST /api/v1/auth/login
POST /api/v1/auth/login/mfa
POST /api/v1/auth/logout
POST /api/v1/auth/mfa/totp
POST /api/v1/auth/mfa/totp/enrollment
POST /api/v1/auth/mfa/{method}/remove
POST /api/v1/auth/password
POST /api/v1/batches [action=batches.create]
POST /api/v1/batches/{id}/cancel [action=batches.cancel]
POST /api/v1/benchmarks [action=benchmarks.run]
POST /api/v1/benchmarks/datasets/import [action=benchmarks.run]
POST /api/v1/benchmarks/models [action=benchmarks.run]
POST /api/v1/benchmarks/probe [action=benchmarks.run]
POST /api/v1/benchmarks/tokenizers/import [action=benchmarks.run]
POST /api/v1/benchmarks/{id}/cancel [action=benchmarks.run]
POST /api/v1/community/copies/{id}/clone [action=templates.manage]
POST /api/v1/community/imports [action=templates.manage]
POST /api/v1/community/imports/preview [action=templates.manage]
POST /api/v1/community/imports/resolve-link [action=templates.read]
POST /api/v1/deployments [action=deployments.create]
POST /api/v1/deployments/preflight [action=deployments.create]
POST /api/v1/deployments/{id}/catalog-template [action=deployments.read]
POST /api/v1/deployments/{id}/clone [action=deployments.create]
POST /api/v1/deployments/{id}/image-sources/refresh [action=deployments.update]
POST /api/v1/deployments/{id}/restart [action=deployments.operate]
POST /api/v1/deployments/{id}/schedule [action=deployments.update]
POST /api/v1/deployments/{id}/sleep [action=deployments.operate]
POST /api/v1/deployments/{id}/start [action=deployments.operate]
POST /api/v1/deployments/{id}/stop [action=deployments.operate]
POST /api/v1/deployments/{id}/units/retry [action=deployments.operate]
POST /api/v1/deployments/{id}/units/suggest [action=deployments.read]
POST /api/v1/deployments/{id}/wake [action=deployments.operate]
POST /api/v1/deployments/{id}/wake-on-request [action=deployments.operate]
POST /api/v1/diagnostics/bundles [action=diagnostics.manage]
POST /api/v1/diagnostics/debug-session [action=diagnostics.manage]
POST /api/v1/evaluate [action=deployments.create]
POST /api/v1/experience/password [action=server.configure]
POST /api/v1/experience/reset [action=server.configure]
POST /api/v1/images/import [action=images.manage]
POST /api/v1/images/nodes/{uuid}/preview-archive-path [action=images.manage]
POST /api/v1/images/nodes/{uuid}/runtime-images/inspect [action=images.manage]
POST /api/v1/images/preview-archive-url [action=images.manage]
POST /api/v1/images/sync [action=images.manage]
POST /api/v1/images/{id}/nodes/{uuid}/cancel [action=images.distribute]
POST /api/v1/images/{id}/nodes/{uuid}/inspect [action=images.manage]
POST /api/v1/images/{id}/nodes/{uuid}/sync [action=images.distribute]
POST /api/v1/images/{id}/nodes/{uuid}/sync/probe [action=images.distribute]
POST /api/v1/images/{id}/nodes/{uuid}/sync/retry [action=images.distribute]
POST /api/v1/inference-templates/channels/{channel} [action=templates.manage]
POST /api/v1/inference-templates/clone [action=templates.manage]
POST /api/v1/inference-templates/evaluate [action=templates.manage]
POST /api/v1/inference-templates/import [action=templates.manage]
POST /api/v1/inference-templates/official [action=templates.manage]
POST /api/v1/inference-templates/sync [action=templates.manage]
POST /api/v1/instances/{uuid}/restart [action=instances.operate]
POST /api/v1/instances/{uuid}/sleep [action=instances.operate]
POST /api/v1/instances/{uuid}/wake [action=instances.operate]
POST /api/v1/kube/clusters [action=clusters.manage]
POST /api/v1/kube/clusters/{uuid}/apply [action=clusters.manage]
POST /api/v1/kube/clusters/{uuid}/remove [action=clusters.manage]
POST /api/v1/kube/clusters/{uuid}/revoke [action=clusters.manage]
POST /api/v1/kube/conflict
POST /api/v1/kube/enroll
POST /api/v1/kube/precheck [action=clusters.manage]
POST /api/v1/mcp [action=mcp.call]
POST /api/v1/models [action=models.create]
POST /api/v1/models/batch-delete [action=models.delete]
POST /api/v1/models/local [action=models.create]
POST /api/v1/models/local/preview [action=models.create]
POST /api/v1/models/preview-url [action=models.create]
POST /api/v1/models/quick-register [action=models.create]
POST /api/v1/models/register-url [action=models.create]
POST /api/v1/models/{id}/copy [action=models.distribute]
POST /api/v1/models/{id}/download [action=models.distribute]
POST /api/v1/models/{id}/download/cancel [action=models.distribute]
POST /api/v1/models/{id}/metadata/refresh [action=models.update]
POST /api/v1/models/{id}/nodes/{uuid}/cache/retry [action=models.distribute]
POST /api/v1/models/{id}/nodes/{uuid}/sync [action=models.distribute]
POST /api/v1/models/{id}/nodes/{uuid}/sync/cancel [action=models.distribute]
POST /api/v1/models/{id}/nodes/{uuid}/sync/probe [action=models.distribute]
POST /api/v1/models/{id}/register-path [action=models.distribute]
POST /api/v1/networks [action=networks.manage]
POST /api/v1/networks/{id}/attachments [action=networks.manage]
POST /api/v1/networks/{id}/attachments/batch [action=networks.manage]
POST /api/v1/networks/{id}/hcas [action=networks.manage]
POST /api/v1/networks/{id}/tests [action=networks.test]
POST /api/v1/networks/{id}/tests/estimate [action=networks.test]
POST /api/v1/nodes [action=nodes.enroll]
POST /api/v1/nodes/install [action=nodes.enroll]
POST /api/v1/nodes/precheck [action=nodes.enroll]
POST /api/v1/nodes/{uuid}/connection-diagnostics [action=nodes.access]
POST /api/v1/nodes/{uuid}/doctor [action=nodes.operate]
POST /api/v1/nodes/{uuid}/evict [action=nodes.operate]
POST /api/v1/nodes/{uuid}/gpus/recheck [action=nodes.operate]
POST /api/v1/nodes/{uuid}/recovery/probe [action=nodes.access]
POST /api/v1/nodes/{uuid}/runtime/restart [action=pull.manage]
POST /api/v1/nodes/{uuid}/token/regenerate [action=nodes.access]
POST /api/v1/nodes/{uuid}/upgrade [action=nodes.operate]
POST /api/v1/notices/read
POST /api/v1/platform-tokens [action=platform_tokens.manage]
POST /api/v1/playground/v1/* [action=playground.use]
POST /api/v1/plugins/install [action=plugins.manage]
POST /api/v1/plugins/overrides [action=plugins.manage]
POST /api/v1/plugins/{id}/disable [action=plugins.manage]
POST /api/v1/plugins/{id}/enable [action=plugins.manage]
POST /api/v1/plugins/{id}/restart [action=plugins.manage]
POST /api/v1/plugins/{id}/rollback [action=plugins.manage]
POST /api/v1/plugins/{id}/upgrade [action=plugins.manage]
POST /api/v1/priority-classes [action=priority_classes.manage]
POST /api/v1/providers [action=providers.manage]
POST /api/v1/providers/test [action=providers.manage]
POST /api/v1/providers/{id}/install [action=providers.instances]
POST /api/v1/providers/{id}/instances [action=providers.instances]
POST /api/v1/providers/{id}/instances/{externalID}/power [action=providers.instances]
POST /api/v1/providers/{id}/instances/{externalID}/resize [action=providers.instances]
POST /api/v1/providers/{id}/sync [action=providers.manage]
POST /api/v1/providers/{id}/test [action=providers.manage]
POST /api/v1/pull/credentials [action=pull_credentials.manage]
POST /api/v1/pull/credentials/{id}/test [action=pull_credentials.manage]
POST /api/v1/pull/proxies [action=pull.manage]
POST /api/v1/pull/registry-credentials [action=pull_credentials.manage]
POST /api/v1/pull/registry-credentials/{id}/test [action=pull_credentials.manage]
POST /api/v1/pull/source-rules [action=pull.manage]
POST /api/v1/pull/source-rules/test [action=pull.manage]
POST /api/v1/pull/sync-groups [action=pull.manage]
POST /api/v1/server/outbound-policy/check [action=server.configure]
POST /api/v1/server/restart [action=server.configure]
POST /api/v1/slurm/clusters [action=clusters.manage]
POST /api/v1/slurm/clusters/{uuid}/apply [action=clusters.manage]
POST /api/v1/slurm/clusters/{uuid}/remove [action=clusters.manage]
POST /api/v1/slurm/clusters/{uuid}/revoke [action=clusters.manage]
POST /api/v1/slurm/enroll
POST /api/v1/slurm/gpu-nodes
POST /api/v1/ssh-key/rotate [action=nodes.access]
POST /api/v1/storages [action=storages.manage]
POST /api/v1/storages/probe [action=storages.manage]
POST /api/v1/storages/{id}/cache/reconcile [action=storages.manage]
POST /api/v1/storages/{id}/files/mkdir [action=storages.files]
POST /api/v1/storages/{id}/files/rename [action=storages.files]
POST /api/v1/storages/{id}/import [action=storages.manage]
POST /api/v1/storages/{id}/remount [action=storages.manage]
POST /api/v1/storages/{id}/scan [action=storages.manage]
POST /api/v1/telemetry/export/test [action=settings.manage]
POST /api/v1/tenants [action=tenants.manage]
POST /api/v1/tenants/{id}/disable [action=tenants.manage]
POST /api/v1/tenants/{id}/enable [action=tenants.manage]
POST /api/v1/updates/prefetch
POST /api/v1/updates/server [action=server.upgrade]
POST /api/v1/updates/server/upload [action=server.upgrade]
POST /api/v1/users [action=users.manage]
POST /api/v1/users/{id}/disable [action=users.manage]
POST /api/v1/users/{id}/enable [action=users.manage]
POST /api/v1/users/{id}/grant-admin [action=users.manage]
POST /api/v1/users/{id}/identities [action=users.manage]
POST /api/v1/users/{id}/lock [action=users.manage]
POST /api/v1/users/{id}/mfa/reset [action=users.manage]
POST /api/v1/users/{id}/password [action=users.manage]
POST /api/v1/users/{id}/revoke-admin [action=users.manage]
POST /api/v1/users/{id}/revoke-api-keys [action=users.manage]
POST /api/v1/users/{id}/unlock [action=users.manage]
POST /serve/*
POST /v1/*
PUT /*
PUT /api/v1/access-address [action=server.configure]
PUT /api/v1/apikeys/{prefix}/priority [action=priority_classes.assign]
PUT /api/v1/apikeys/{prefix}/scope [action=apikeys.manage]
PUT /api/v1/auth/display-name
PUT /api/v1/data-retention [action=settings.manage]
PUT /api/v1/deployments/{id} [action=deployments.update]
PUT /api/v1/deployments/{id}/dgpu [action=deployments.update]
PUT /api/v1/deployments/{id}/health-check [action=deployments.update]
PUT /api/v1/deployments/{id}/node-replacement [action=deployments.update]
PUT /api/v1/deployments/{id}/pd [action=deployments.update]
PUT /api/v1/deployments/{id}/placement-mode [action=deployments.update]
PUT /api/v1/deployments/{id}/replicas [action=deployments.operate]
PUT /api/v1/deployments/{id}/requirements [action=deployments.update]
PUT /api/v1/deployments/{id}/routing [action=deployments.update]
PUT /api/v1/deployments/{id}/schedule/{sid} [action=deployments.update]
PUT /api/v1/deployments/{id}/tokenize [action=deployments.update]
PUT /api/v1/deployments/{id}/yield-policy [action=deployments.update]
PUT /api/v1/experience/enabled [action=server.configure]
PUT /api/v1/kube/clusters/{uuid} [action=clusters.manage]
PUT /api/v1/kube/clusters/{uuid}/pools [action=clusters.manage]
PUT /api/v1/mcp/settings [action=mcp.configure]
PUT /api/v1/networks/{id} [action=networks.manage]
PUT /api/v1/networks/{id}/attachments/{attachmentID} [action=networks.manage]
PUT /api/v1/networks/{id}/attachments/{attachmentID}/label [action=networks.manage]
PUT /api/v1/nodes/{uuid}/gpus/scheduling [action=nodes.operate]
PUT /api/v1/nodes/{uuid}/labels [action=nodes.update]
PUT /api/v1/nodes/{uuid}/management-roles [action=networks.manage]
PUT /api/v1/nodes/{uuid}/network [action=networks.manage]
PUT /api/v1/nodes/{uuid}/scheduling [action=nodes.operate]
PUT /api/v1/nodes/{uuid}/server-dial-address [action=nodes.access]
PUT /api/v1/nodes/{uuid}/server-url [action=nodes.access]
PUT /api/v1/nodes/{uuid}/ssh [action=nodes.access]
PUT /api/v1/playground/v1/* [action=playground.use]
PUT /api/v1/priority-classes/{name} [action=priority_classes.manage]
PUT /api/v1/priority-classes/{name}/default [action=priority_classes.manage]
PUT /api/v1/providers/{id} [action=providers.manage]
PUT /api/v1/pull/credentials/{id} [action=pull_credentials.manage]
PUT /api/v1/pull/proxies/order [action=pull.manage]
PUT /api/v1/pull/proxies/{id} [action=pull.manage]
PUT /api/v1/pull/registry-credentials/{id} [action=pull_credentials.manage]
PUT /api/v1/pull/source-rules/order [action=pull.manage]
PUT /api/v1/pull/source-rules/{id} [action=pull.manage]
PUT /api/v1/pull/sync-groups/{id} [action=pull.manage]
PUT /api/v1/server/listen [action=server.configure]
PUT /api/v1/server/outbound-policy [action=server.configure]
PUT /api/v1/server/template-repository [action=server.configure]
PUT /api/v1/settings/{key} [action=settings.manage]
PUT /api/v1/slurm/clusters/{uuid} [action=clusters.manage]
PUT /api/v1/ssh-key [action=nodes.access]
PUT /api/v1/storages/{id}/files/upload [action=storages.files]
PUT /api/v1/telemetry/export [action=settings.manage]
PUT /api/v1/updates/auto-check [action=server.upgrade]
PUT /api/v1/updates/channel [action=server.upgrade]
PUT /api/v1/usage-report/enabled [action=server.configure]
PUT /api/v1/users/{id}/display-name [action=users.manage]
PUT /serve/*
PUT /v1/*
QUERY /*
QUERY /api/v1/playground/v1/* [action=playground.use]
QUERY /serve/*
QUERY /v1/*
TRACE /*
TRACE /api/v1/playground/v1/* [action=playground.use]
TRACE /serve/*
TRACE /v1/*
`
