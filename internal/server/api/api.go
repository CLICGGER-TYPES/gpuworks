// Package api wires the REST/SSE surface (chi) and maps store entities to DTOs.
package api

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
)

// Router builds the top-level HTTP handler.
func Router(d Deps, policies ...auth.SessionPolicy) http.Handler {
	return routerAt(d, time.Now, policies...)
}

// routerAt is Router whose clock (public route limits, sign-in codes) is now.
func routerAt(d Deps, now func() time.Time, policies ...auth.SessionPolicy) http.Handler {
	policy := auth.SessionPolicy{}.Normalized()
	if len(policies) > 0 {
		policy = policies[0].Normalized()
	}
	a := &apiHandlers{d: d, sessionPolicy: policy}
	// One limiter for every route anyone may call (the core's sign-in
	// routes and the extensions' AccessPublic routes), made before any
	// request: a handler never creates it.
	a.publicLimits, a.clock = newPublicLimiter(publicLimiterCapacity), now
	a.slurm = a.resolveSlurmMemory()
	a.kubeConflicts = newKubeConflictTracker(now)

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.Recoverer)
	r.Use(answerScope) // what writeErr knows of the request (write_ledger.go)
	r.Use(a.countUsage)
	a.aiAsks.limit, a.mcpCalls.limit = aiAsksPerUser, mcpCallsPerUser
	r.Use(a.securityHeaders)
	// Before authentication and every handler: what a limit on the whole
	// server does not serve (platform_limit.go). Nothing without a limiter.
	r.Use(a.platformGuard(r))
	r.NotFound(a.routingError(http.StatusNotFound))
	r.MethodNotAllowed(a.routingError(http.StatusMethodNotAllowed))

	// Agent long-connection endpoint (WS upgrade → yamux). Authentication is
	// performed by the hub's per-node-token handshake, not management JWT.
	r.Get("/api/v1/agent/connect", d.AgentConnect)

	// Install script (curl | sh, with an explicit per-node token).
	if d.InstallSh != nil {
		r.Get("/install.sh", d.InstallSh)
	}

	// Kubernetes manifest, fetched by `kubectl apply -f` with the cluster's
	// enrollment token in place of a login.
	r.Get("/kube/manifest.yaml", a.kubeManifestByToken)
	// The check after an apply, fetched by `curl … | bash` the same way.
	r.Get("/kube/check.sh", a.kubeCheckByToken)

	// Slurm health-check scripts, fetched by `curl … | sudo sh` and by the
	// controller's setup, with the cluster's enrollment token in place of a login.
	r.Get("/slurm/setup.sh", a.slurmSetupByToken)
	r.Get("/slurm/check.sh", a.slurmCheckByToken)
	r.Get("/slurm/token-status", a.slurmTokenStatus)

	// Data plane: OpenAI-compatible /v1 and the deployments' own addresses
	// (/serve/<served name>/...). ProxyV1 owns API-key auth for every
	// endpoint, including /v1/models and the batch files.
	if d.ProxyV1 != nil {
		r.Handle("/v1/*", d.ProxyV1)
		r.Handle(inferenceapi.ServePrefix+"*", d.ProxyV1)
	}

	r.Route("/api/v1", func(sub chi.Router) {
		// Every core route is bound to the check of its action
		// (route_actions_table.go) as it is registered; the extensions
		// mount on sub, below, with their own checks.
		var r chi.Router = coreRoutes{Router: sub, prefix: "/api/v1", store: d.Store}
		r.Get("/readyz", a.ready)
		r.Get("/entry-proof", a.entryProof)
		r.Post("/auth/login", a.login)
		a.mfaRoutes(r) // second factors, their own auth per route (auth_mfa.go)
		// A Kubernetes node's agent authenticates with the enrollment token.
		r.Post("/kube/enroll", a.kubeEnroll)
		r.Post("/kube/conflict", a.kubeReportConflict)
		// A Slurm node's agent authenticates with the enrollment token, and
		// later reports its cluster's GPU nodes with its own node token.
		r.Post("/slurm/enroll", a.slurmEnroll)
		r.Post("/slurm/gpu-nodes", a.slurmReportGPUNodes)
		r.Post("/auth/logout", a.logout)
		// Signing in through an identity connector (sign_in.go).
		a.signInRoutes(r)
		// Open to the sign-in page; it reveals nothing (see prefetchUpdates).
		r.Post("/updates/prefetch", a.prefetchUpdates)
		// Open to the sign-in page, which shows the product name and logo.
		r.Get("/branding", a.getBranding)
		r.With(a.managementAuth).Get("/auth/me", a.me)
		a.pluginRoutes(r)
		r.With(a.managementAuth, sessionOnly).Post("/auth/activity", a.activity)
		r.With(a.managementAuth, sessionOnly).Post("/auth/password", a.changePassword)
		r.With(a.managementAuth, sessionOnly).Put("/auth/display-name", a.setOwnDisplayName)
		// Accounts and external identities (ADR 0085): users.read and
		// users.manage, an administrator's, from a login session, like
		// platform tokens.
		r.Group(func(r chi.Router) {
			r.Use(a.managementAuth, sessionOnly)
			r.Get("/users", a.listUsers)
			r.Post("/users", a.createUser)
			r.Post("/users/{id}/password", a.resetUserPassword)
			r.Post("/users/{id}/disable", a.disableUser)
			r.Post("/users/{id}/enable", a.enableUser)
			r.Post("/users/{id}/lock", a.lockUser)
			r.Post("/users/{id}/unlock", a.unlockUser)
			r.Post("/users/{id}/revoke-api-keys", a.revokeUserAPIKeys)
			r.Post("/users/{id}/grant-admin", a.grantAdmin)
			r.Post("/users/{id}/revoke-admin", a.revokeAdmin)
			r.Put("/users/{id}/display-name", a.setUserDisplayName)
			r.Get("/users/{id}/identities", a.listUserIdentities)
			r.Post("/users/{id}/identities", a.linkUserIdentity)
			r.Delete("/users/{id}/identities/{identityID}", a.unlinkUserIdentity)
		})
		r.Group(func(r chi.Router) { a.tenantRoutes(r) })
		// Platform tokens are managed from a login session only, so no token
		// can mint itself a wider one.
		r.Group(func(r chi.Router) {
			r.Use(a.managementAuth, sessionOnly)
			r.Get("/platform-tokens", a.listPlatformTokens)
			r.Post("/platform-tokens", a.createPlatformToken)
			r.Delete("/platform-tokens/{id}", a.deletePlatformToken)
		})
		// MCP serves read-only tools, so a read token may POST to it.
		r.With(a.managementAuth, a.requireMCPEnabled).Post("/mcp", a.mcp)
		r.Group(func(r chi.Router) {
			r.Use(a.managementAuth, tokensWithinScope)
			r.Use(compressJSON)
			r.Get("/healthz", a.managementHealth)
			r.Get("/peer-transfers", a.peerTransferSnapshot)
			r.Get("/engines", a.engines)
			r.Get("/accelerator-vendors", a.acceleratorVendors)
			r.Get("/nodes", a.listNodes)
			r.Get("/nodes/facets", a.nodeFacets)
			r.Get("/dashboard/summary", a.dashboardSummary)
			r.Get("/dashboard/attention", a.dashboardAttention)
			r.Post("/nodes", a.createNode)
			r.Get("/kube/clusters", a.listKubeClusters)
			r.Get("/kube/defaults", a.kubeDefaults)
			r.Post("/kube/clusters", a.createKubeCluster)
			r.Post("/kube/precheck", a.kubePrecheck)
			r.Get("/kube/clusters/{uuid}/manifest", a.kubeClusterManifest)
			r.Get("/kube/clusters/{uuid}/rollout", a.kubeClusterRollout)
			r.Post("/kube/clusters/{uuid}/revoke", a.revokeKubeCluster)
			r.Put("/kube/clusters/{uuid}", a.updateKubeCluster)
			r.Put("/kube/clusters/{uuid}/pools", a.setKubeClusterPools)
			r.Delete("/kube/clusters/{uuid}", a.deleteKubeCluster)
			r.Post("/kube/clusters/{uuid}/apply", a.applyKubeCluster)
			r.Post("/kube/clusters/{uuid}/remove", a.removeKubeCluster)
			r.Get("/slurm/clusters", a.listSlurmClusters)
			r.Get("/slurm/defaults", a.slurmDefaults)
			r.Post("/slurm/clusters", a.createSlurmCluster)
			r.Put("/slurm/clusters/{uuid}", a.updateSlurmCluster)
			r.Get("/slurm/clusters/{uuid}/setup", a.slurmClusterSetup)
			r.Get("/slurm/clusters/{uuid}/script", a.slurmClusterScript)
			r.Post("/slurm/clusters/{uuid}/revoke", a.revokeSlurmCluster)
			r.Delete("/slurm/clusters/{uuid}", a.deleteSlurmCluster)
			r.Post("/slurm/clusters/{uuid}/apply", a.applySlurmCluster)
			r.Post("/slurm/clusters/{uuid}/remove", a.removeSlurmCluster)
			r.Get("/agent/rejects", a.listRejects)
			r.Get("/agent/upgrade-errors", a.listUpgradeErrors)
			r.Post("/agent-upgrades/preview", a.previewAgentUpgrade)
			r.Post("/agent-upgrades", a.createAgentUpgrade)
			r.Get("/agent-upgrades", a.listAgentUpgrades)
			r.Get("/agent-upgrades/summary", a.agentFleetSummary)
			r.Get("/agent-upgrades/{id}", a.getAgentUpgrade)
			r.Get("/agent-upgrades/{id}/items", a.agentUpgradeItems)
			r.Post("/agent-upgrades/{id}/stop", a.stopAgentUpgrade)
			r.Post("/agent-upgrades/{id}/continue-preview", a.continueAgentUpgradePreview)
			r.Post("/agent-upgrades/{id}/items/{uuid}/release", a.releaseAgentUpgrade)
			r.Post("/nodes/precheck", a.precheckNode)
			r.Post("/nodes/install", a.installNode)
			r.Get("/nodes/{uuid}", a.getNode)
			r.Get("/nodes/{uuid}/fs", a.nodeFSList)
			r.Post("/nodes/{uuid}/doctor", a.nodeDoctor)
			r.Patch("/nodes/{uuid}/runtime", a.updateNodeRuntime)
			r.Patch("/nodes/{uuid}/accelerator", a.updateNodeAccelerator)
			r.Post("/nodes/{uuid}/upgrade", a.upgradeNode)
			r.Put("/nodes/{uuid}/labels", a.updateNodeLabels)
			r.Put("/nodes/{uuid}/scheduling", a.setNodeScheduling)
			r.Put("/nodes/{uuid}/gpus/scheduling", a.setCardScheduling)
			r.Post("/nodes/{uuid}/gpus/recheck", a.recheckCard)
			r.Get("/nodes/{uuid}/health-checks", a.nodeHealthChecks)
			r.Get("/nodes/{uuid}/health-checks/detail", a.nodeHealthCheckDetail)
			r.Get("/nodes/{uuid}/health-records", a.nodeHealthRecords)
			r.Get("/nodes/{uuid}/replicas", a.nodeReplicas)
			r.Post("/nodes/{uuid}/evict", a.evictNode)
			r.Patch("/nodes/{uuid}/name", a.renameNode)
			r.Get("/nodes/{uuid}/network", a.nodeNetworkRemoved)
			r.Get("/nodes/{uuid}/pull-proxy", a.getNodePullProxy)
			r.Get("/nodes/{uuid}/networks", a.getNodeNetworks)
			r.Put("/nodes/{uuid}/management-roles", a.putNodeManagementRoles)
			r.Patch("/nodes/management-roles", a.patchManagementRoles)
			r.Put("/nodes/{uuid}/network", a.nodeNetworkRemoved)
			r.Post("/nodes/{uuid}/runtime/restart", a.restartNodeRuntime)
			r.Get("/ssh-key", a.getPlatformSSHKey)
			r.Put("/ssh-key", a.importPlatformSSHKey)
			r.Post("/ssh-key/rotate", a.rotatePlatformSSHKey)
			r.Get("/nodes/{uuid}/ssh", a.getNodeSSH)
			r.Put("/nodes/{uuid}/ssh", a.putNodeSSH)
			r.Delete("/nodes/{uuid}/ssh", a.deleteNodeSSH)
			r.Put("/nodes/{uuid}/server-dial-address", a.putNodeServerDialAddress)
			r.Put("/nodes/{uuid}/server-url", a.putNodeServerURL)
			r.Post("/nodes/{uuid}/recovery/probe", a.probeNodeRecovery)
			r.Post("/nodes/{uuid}/connection-diagnostics", a.nodeConnectionDiagnostics)
			r.Post("/nodes/{uuid}/token/regenerate", a.regenerateNodeToken)
			r.Delete("/nodes/{uuid}", a.deleteNode)
			r.Get("/events", a.events) // SSE stream of change events

			// Models.
			r.Get("/models", a.listModels)
			r.Get("/models/catalog", a.modelCatalog)
			r.Post("/models", a.createModel)
			r.Post("/models/quick-register", a.quickRegisterModel)
			r.Post("/models/local/preview", a.previewLocalModel)
			r.Post("/models/local", a.registerLocalModel)
			r.Post("/models/preview-url", a.previewURLModel)
			r.Post("/models/register-url", a.registerURLModel)
			r.Get("/models/{id}/logo", a.getModelLogo)
			r.Get("/models/presence", a.modelPresence)
			r.Get("/models/{id}", a.getModel)
			r.Post("/models/batch-delete", a.batchDeleteModels)
			r.Delete("/models/{id}", a.deleteModel)
			r.Patch("/models/{id}", a.updateModel)
			r.Patch("/models/{id}/inference-config", a.updateModelInferenceConfig)
			r.Post("/models/{id}/metadata/refresh", a.refreshModelMetadata)
			r.Post("/models/{id}/download", a.downloadModel)
			r.Post("/models/{id}/download/cancel", a.cancelModelDownload)
			r.Post("/models/{id}/copy", a.copyModel)
			r.Post("/models/{id}/nodes/{uuid}/cache/retry", a.retryModelCache)
			r.Delete("/models/{id}/storages/{storage_id}", a.deleteModelInStorage)
			r.Post("/models/{id}/register-path", a.registerModelPath)
			r.Post("/models/{id}/nodes/{uuid}/sync", a.syncModelToNode)
			r.Post("/models/{id}/nodes/{uuid}/sync/probe", a.probeModelToNode)
			r.Post("/models/{id}/nodes/{uuid}/sync/cancel", a.cancelModelSync)
			r.Delete("/models/{id}/nodes/{uuid}", a.evictModelNode)

			// Image catalog and storage policies.
			r.Get("/images", a.listImages)
			r.Get("/images/versions", a.listImageVersions)
			r.Get("/images/engines", a.listImageEngines)
			r.Get("/images/community/repos", a.listCommunityRepos)
			r.Get("/images/community/browse", a.browseCommunityImages)
			r.Patch("/images/versions/{id}", a.patchImageVersion)
			r.Get("/images/{id}", a.getImage)
			r.Patch("/images/{id}", a.patchImageSeries)
			r.Delete("/images/{id}", a.deleteImage)
			r.Delete("/image-series/{id}", a.deleteImageSeries)
			r.Post("/images/import", a.importImages)
			r.Post("/images/sync", a.syncImagesManifest)
			r.Post("/images/preview-archive-url", a.previewImageArchiveURL)
			r.Post("/images/nodes/{uuid}/preview-archive-path", a.previewImageArchivePath)
			r.Get("/images/nodes/{uuid}/runtime-images", a.listRuntimeImages)
			r.Post("/images/nodes/{uuid}/runtime-images/inspect", a.inspectRuntimeImage)
			r.Post("/images/{id}/nodes/{uuid}/sync", a.syncImageToNode)
			r.Post("/images/{id}/nodes/{uuid}/sync/probe", a.probeImageToNode)
			r.Post("/images/{id}/nodes/{uuid}/sync/retry", a.retryImageToNode)
			r.Post("/images/{id}/nodes/{uuid}/cancel", a.cancelImageToNode)
			r.Delete("/images/{id}/nodes/{uuid}", a.removeImageFromNode)
			r.Post("/images/{id}/nodes/{uuid}/inspect", a.inspectImageOnNode)
			r.Get("/storages", a.listStorages)
			r.Get("/storages/usage", a.storageUsage)
			r.Get("/storages/settings", a.getStorageSettings)
			r.Patch("/storages/settings", a.patchStorageSettings)
			r.Post("/storages", a.createStorage)
			r.Post("/storages/probe", a.probeStorage)
			r.Get("/storages/{id}", a.getStorage)
			r.Patch("/storages/{id}", a.patchStorage)
			r.Patch("/storages/{id}/node-overrides", a.patchStorageNodeOverrides)
			r.Post("/storages/{id}/cache/reconcile", a.reconcileStorageCache)
			r.Post("/storages/{id}/remount", a.remountStorage)
			r.Delete("/storages/{id}", a.deleteStorage)
			r.Get("/storages/{id}/control-planes", a.storageControlPlanes)
			r.Get("/storages/{id}/model-files", a.storageModelFiles)
			r.Post("/storages/{id}/scan", a.scanStorage)
			r.Post("/storages/{id}/import", a.importStorageModels)
			r.Delete("/storages/{id}/cache", a.clearStorageCache)
			// Storage files (ADR 0053): browsing included, storages.files.
			r.Get("/storages/{id}/files", a.listStorageFiles)
			r.Delete("/storages/{id}/files", a.deleteStorageFile)
			r.Get("/storages/{id}/files/download", a.downloadStorageFile)
			r.Put("/storages/{id}/files/upload", a.uploadStorageFile)
			r.Post("/storages/{id}/files/mkdir", a.mkdirStorageFile)
			r.Post("/storages/{id}/files/rename", a.renameStorageFile)

			// Inference templates and deployments.
			r.Get("/inference-templates", a.listInferenceTemplates)
			r.Get("/inference-templates/index", a.listInferenceTemplateIndex)
			a.onlineTemplateRoutes(r)
			a.communityRoutes(r)
			r.Get("/inference-templates/organizations", a.listInferenceTemplateOrganizations)
			r.Get("/inference-templates/chips", a.listTemplateChips)
			r.Get("/inference-templates/chips/resolve", a.resolveTemplateChip)
			r.Get("/inference-templates/my-chips", a.listDetectedTemplateChips)
			r.Get("/inference-templates/schema", a.inferenceTemplateSchema)
			r.Get("/inference-templates/summary", a.summarizeInferenceTemplates)
			r.Get("/inference-templates/weight-models", a.listTemplateWeightModels)
			r.Get("/inference-templates/weight-source-probe", a.probeTemplateWeightSource)
			r.Get("/inference-templates/export", a.exportTemplate)
			r.Get("/inference-templates/export/{digest}", a.exportInferenceTemplatePackage)
			r.Get("/inference-templates/model/*", a.getInferenceTemplate)
			r.Get("/inference-templates/yaml", a.inferenceTemplateYAML)
			r.Post("/inference-templates/clone", a.cloneInferenceTemplate)
			r.Post("/inference-templates/import", a.importInferenceTemplates)
			r.Post("/inference-templates/evaluate", a.evaluateInferenceTemplates)
			r.Delete("/inference-templates", a.deleteInferenceTemplate)
			r.Delete("/inference-templates/spec", a.deleteInferenceTemplateSpec)
			r.Post("/inference-templates/sync", a.syncInferenceTemplates)
			r.Post("/inference-templates/official", a.uploadOfficialInferenceCatalog)
			r.Get("/deployments", a.listDeployments)
			r.Get("/routing-policies", a.routingPolicies)
			r.Post("/deployments/preflight", a.distributedPreflight)
			r.Post("/deployments", a.createDeployment)
			r.Get("/deployments/{id}", a.getDeployment)
			r.Get("/deployments/{id}/candidates", a.deploymentCandidates)
			r.Get("/deployments/{id}/draft", a.getDeploymentDraft)
			r.Get("/deployments/{id}/example", a.getDeploymentExample)
			r.Put("/deployments/{id}", a.editDeployment)
			r.Put("/deployments/{id}/requirements", a.setDeploymentRequirements)
			r.Put("/deployments/{id}/routing", a.setRoutingPolicy)
			r.Put("/deployments/{id}/health-check", a.setHealthCheck)
			r.Put("/deployments/{id}/tokenize", a.setTokenize)
			r.Put("/deployments/{id}/dgpu", a.setDeploymentDGPUQuota)
			r.Post("/deployments/{id}/clone", a.cloneDeployment)
			r.Post("/deployments/{id}/image-sources/refresh", a.refreshDeploymentImageSources)
			r.Post("/deployments/{id}/catalog-template", a.exportCatalogTemplate)
			r.Post("/deployments/{id}/stop", a.stopDeployment)
			r.Post("/deployments/{id}/start", a.startDeployment)
			r.Put("/deployments/{id}/pd", a.updatePD)
			r.Put("/deployments/{id}/replicas", a.scaleReplicas)
			r.Post("/deployments/{id}/restart", a.restartDeployment)
			r.Post("/deployments/{id}/units/retry", a.retryUnit)
			r.Post("/deployments/{id}/units/suggest", a.suggestUnit)
			r.Delete("/deployments/{id}", a.deleteDeployment)
			r.Post("/deployments/{id}/sleep", a.sleepDeployment)
			r.Post("/deployments/{id}/wake", a.wakeDeployment)
			r.Delete("/deployments/{id}/wake-waiting", a.endWakeWaiting)
			r.Post("/deployments/{id}/wake-on-request", a.releaseSleepHold)
			r.Get("/deployments/{id}/schedule", a.listSchedule)
			r.Post("/deployments/{id}/schedule", a.createSchedule)
			r.Put("/deployments/{id}/schedule/{sid}", a.updateSchedule)
			r.Delete("/deployments/{id}/schedule/{sid}", a.deleteSchedule)
			r.Put("/deployments/{id}/node-replacement", a.setNodeReplacement)
			r.Put("/deployments/{id}/yield-policy", a.setYieldPolicy)
			r.Put("/deployments/{id}/placement-mode", a.setPlacementMode)
			// A deployment's own timeline, including scheduling outcomes
			// recorded before any instance existed.
			r.Get("/deployments/{id}/events", a.deploymentEvents)
			r.Post("/evaluate", a.evaluate)
			r.Get("/benchmarks", a.listBenchmarks)
			r.Get("/benchmarks/meta", a.getBenchmarkMeta)
			r.Post("/benchmarks", a.createBenchmark)
			r.Post("/benchmarks/probe", a.probeBenchmark)
			r.Post("/benchmarks/models", a.listBenchmarkModels)
			r.Post("/benchmarks/datasets/import", a.importBenchmarkDataset)
			r.Post("/benchmarks/tokenizers/import", a.importBenchmarkTokenizer)
			r.Get("/benchmarks/{id}", a.getBenchmark)
			r.Get("/benchmarks/{id}/curve", a.getBenchmarkCurve)
			r.Get("/benchmarks/{id}/report", a.downloadBenchmarkReport)
			r.Delete("/benchmarks/{id}", a.deleteBenchmark)
			r.Get("/benchmarks/{id}/points/{seq}/detail", a.downloadBenchmarkDetail)
			r.Get("/benchmarks/{id}/points/{seq}/timeline", a.getBenchmarkRequestTimeline)
			r.Post("/benchmarks/{id}/cancel", a.cancelBenchmark)

			// Instances.
			r.Get("/instances", a.listInstances)
			r.Get("/instances/{uuid}", a.getInstance)
			r.Get("/instances/{uuid}/launch-facts", a.getInstanceLaunchFacts)
			r.Get("/instances/{uuid}/events", a.instanceEvents)
			r.Get("/instances/{uuid}/logs", a.instanceLogs) // SSE
			r.Post("/instances/{uuid}/restart", a.restartInstance)
			r.Post("/instances/{uuid}/sleep", a.sleepInstance)
			r.Post("/instances/{uuid}/wake", a.wakeInstance)

			// API keys.
			r.Get("/apikeys", a.listAPIKeys)
			r.Post("/apikeys", a.createAPIKey)
			r.Delete("/apikeys/{prefix}", a.deleteAPIKey)
			r.Put("/apikeys/{prefix}/scope", a.setAPIKeyScope)
			r.Put("/apikeys/{prefix}/priority", a.setAPIKeyPriority)

			// Request priority classes.
			r.Get("/priority-classes", a.listPriorityClasses)
			r.Post("/priority-classes", a.createPriorityClass)
			r.Put("/priority-classes/{name}", a.updatePriorityClass)
			r.Delete("/priority-classes/{name}", a.deletePriorityClass)
			r.Put("/priority-classes/{name}/default", a.setDefaultPriorityClass)
			r.Get("/mcp/status", a.mcpStatus)
			r.Put("/mcp/settings", a.putMCPSettings)

			// Cloud providers.
			r.Get("/providers/kinds", a.providerKinds)
			r.Get("/providers", a.listProviders)
			r.Post("/providers", a.addProvider)
			r.With(sessionOnly).Get("/providers/{id}", a.getProvider)
			r.Put("/providers/{id}", a.updateProvider)
			r.Delete("/providers/{id}", a.deleteProvider)
			r.Post("/providers/{id}/sync", a.syncProvider)
			r.Post("/providers/test", a.testProviderConnection)
			r.Post("/providers/{id}/test", a.testSavedProviderConnection)
			r.Get("/providers/{id}/clusters", a.providerClusters)
			r.Get("/providers/{id}/hpc-clusters", a.providerHPCClusters)
			r.Post("/providers/{id}/instances", a.createProviderInstance)
			r.Get("/providers/{id}/instances", a.providerInstances)
			r.Delete("/providers/{id}/instances/{externalID}", a.deleteProviderInstance)
			r.Post("/providers/{id}/instances/{externalID}/power", a.powerProviderInstance)
			r.Post("/providers/{id}/instances/{externalID}/resize", a.resizeProviderInstance)
			r.Post("/providers/{id}/install", a.installAgentOnInstance)

			// Networks.
			r.Get("/networks", a.listNetworks)
			r.Post("/networks", a.createNetwork)
			r.Get("/networks/{id}", a.getNetwork)
			r.Get("/networks/{id}/search", a.searchNetworkTargets)
			r.Put("/networks/{id}", a.updateNetwork)
			r.Delete("/networks/{id}", a.deleteNetwork)
			r.Post("/networks/{id}/attachments", a.createNetworkAttachment)
			r.Post("/networks/{id}/attachments/batch", a.attachNetworkBatch)
			r.Post("/networks/{id}/hcas", a.editNetworkHCAs)
			r.Put("/networks/{id}/attachments/{attachmentID}", a.updateNetworkAttachment)
			r.Put("/networks/{id}/attachments/{attachmentID}/label", a.updateNetworkLabel)
			r.Delete("/networks/{id}/attachments/{attachmentID}", a.deleteNetworkAttachment)
			r.Post("/networks/{id}/tests", a.startNetworkTest)
			r.Post("/networks/{id}/tests/estimate", a.estimateNetworkTest)

			// Web terminal (nodes.terminal, an administrator's) in both
			// branches: a host terminal is a root shell on a GPU node, and the
			// container branch is not worth a separate per-deployment
			// authorization model yet. It takes a login session only: a GET
			// that opens a shell is no read, and no platform token, whatever
			// its scope, opens one.
			r.With(sessionOnly).Get("/nodes/{uuid}/terminal", a.nodeTerminal)
			r.Get("/nodes/{uuid}/terminal/settings", a.terminalSettings)
			r.Get("/terminal/sessions", a.terminalSessionsList)

			// Pull settings: where nodes get images and models from.
			r.Get("/pull/source-rules", a.listPullSourceRules)
			r.Post("/pull/source-rules", a.createPullSourceRule)
			r.Put("/pull/source-rules/order", a.orderPullSourceRules)
			r.Post("/pull/source-rules/test", a.testSourceRule)
			r.Put("/pull/source-rules/{id}", a.updatePullSourceRule)
			r.Delete("/pull/source-rules/{id}", a.deletePullSourceRule)
			r.Get("/pull/metadata-sources", a.metadataSources)
			r.Get("/pull/proxies", a.listPullProxies)
			r.Post("/pull/proxies", a.createPullProxy)
			r.Put("/pull/proxies/order", a.orderPullProxies)
			r.Put("/pull/proxies/{id}", a.updatePullProxy)
			r.Delete("/pull/proxies/{id}", a.deletePullProxy)
			r.Get("/pull/sync-groups", a.listSyncGroups)
			r.Post("/pull/sync-groups", a.createSyncGroup)
			r.Put("/pull/sync-groups/{id}", a.updateSyncGroup)
			r.Delete("/pull/sync-groups/{id}", a.deleteSyncGroup)
			r.Get("/pull/credentials", a.listCredentials)
			r.Post("/pull/credentials", a.createCredential)
			r.Put("/pull/credentials/{id}", a.updateCredential)
			r.Delete("/pull/credentials/{id}", a.deleteCredential)
			r.Post("/pull/credentials/{id}/test", a.testCredential)
			r.Get("/pull/registry-credentials", a.registryCredentialsRemoved)
			r.Post("/pull/registry-credentials", a.registryCredentialsRemoved)
			r.Put("/pull/registry-credentials/{id}", a.registryCredentialsRemoved)
			r.Delete("/pull/registry-credentials/{id}", a.registryCredentialsRemoved)
			r.Post("/pull/registry-credentials/{id}/test", a.registryCredentialsRemoved)

			// Settings (network/accel presets, etc.).
			r.Get("/settings", a.getSettings)
			r.Put("/settings/{key}", a.putSetting)
			r.Get("/telemetry/export", a.getTelemetryExport)
			r.Put("/telemetry/export", a.putTelemetryExport)
			r.Post("/telemetry/export/test", a.testTelemetryExport)
			r.Get("/security/settings", a.getSecuritySettings)
			r.Patch("/security/settings", a.patchSecuritySettings)
			r.Patch("/branding", a.patchBranding)
			r.Get("/data-retention", a.getDataRetention)
			r.Put("/data-retention", a.putDataRetention)
			r.Get("/data-retention/status", a.getDataRetentionStatus)
			r.Get("/analytics/usage", analyticsRoute(a, Analytics.Usage))
			r.Get("/analytics/quality", analyticsRoute(a, Analytics.Quality))
			r.Get("/analytics/gpus", analyticsRoute(a, Analytics.GPUs))
			r.Get("/analytics/gpu-time", analyticsRoute(a, Analytics.GPUTime))
			r.Get("/analytics/key-usage", a.getKeyUsage)
			r.Get("/limits", a.getLimits)
			r.Get("/updates", a.getUpdates)
			r.Put("/updates/channel", a.putUpdateChannel)
			r.Put("/updates/auto-check", a.putUpdateAutoCheck)
			r.Get("/updates/server/versions", a.serverVersionChoices)
			r.Get("/updates/server/result", a.serverUpgradeResult)
			r.Post("/updates/server", a.upgradeServerFromChannel)
			r.Post("/updates/server/upload", a.upgradeServerFromUpload)
			r.Get("/usage-report", a.getUsageReport)
			r.Put("/usage-report/enabled", a.putUsageReportEnabled)
			r.Get("/usage-report/preview", a.getUsageReportPreview)
			r.Get("/diagnostics/debug-session", a.getDebugSession)
			r.Post("/diagnostics/debug-session", a.postDebugSession)
			r.Delete("/diagnostics/debug-session", a.deleteDebugSession)
			r.Get("/diagnostics/bundles", a.getDiagnosticsBundles)
			r.Post("/diagnostics/bundles", a.postDiagnosticsBundle)
			r.Get("/diagnostics/bundles/{id}", a.getDiagnosticsBundle)
			r.Get("/diagnostics/bundles/{id}/download", a.downloadDiagnosticsBundle)
			r.Get("/experience", a.getExperience)
			r.Put("/experience/enabled", a.putExperienceEnabled)
			r.Post("/experience/reset", a.postExperienceReset)
			r.Post("/experience/password", a.postExperiencePassword)
			r.Get("/notices", a.getNotices)
			r.Get("/console/manifest", a.consoleManifest)
			r.Post("/notices/read", a.postNoticesRead)
			r.Get("/server/template-repository", a.getTemplateRepository)
			r.Put("/server/template-repository", a.putTemplateRepository)
			r.Get("/server/outbound-policy", a.getServerOutboundPolicy)
			r.Put("/server/outbound-policy", a.putServerOutboundPolicy)
			r.Post("/server/outbound-policy/check", a.checkServerOutboundPolicy)
			r.Get("/server/listen", a.getServerListen)
			r.Put("/server/listen", a.putServerListen)
			r.Post("/server/restart", a.restartServer)
			a.accessAddressRoutes(r)

			// Metrics + logs.
			r.Get("/metrics/query", a.metricsQuery)
			r.Get("/logs/search", a.logsSearch)
			r.Get("/logs/context", a.logsContext)
			r.Get("/logs/histogram", a.logsHistogram)
			r.Get("/monitor/overview", a.monitorOverview)
			r.Get("/scheduling/board", a.schedulingBoard)
			r.Get("/scheduling/overview", a.schedulingOverview)
			r.Get("/scheduling/history", a.schedulingHistory)
			r.Get("/scheduling/timeline", a.schedulingTimeline)
			r.Get("/scheduling/activity", a.schedulingActivity)
			r.Get("/scheduling/yield-policies", a.yieldPolicyDictionary)
			r.Get("/monitor/deployments/{id}", a.monitorDeployment)
			r.Get("/monitor/deployments/{id}/requests", a.monitorRequests)
			r.Get("/monitor/requests/lookup", a.monitorRequestLookup)
			r.Get("/monitor/distributions", a.monitorDistributions)
			r.Get("/monitor/deployments/{id}/latency", a.monitorLatency)
			r.Get("/monitor/deployments/{id}/signals", a.monitorSignals)
			r.Get("/monitor/metrics", a.monitorMetrics)
			r.Get("/monitor/series", a.monitorSeries)
			r.Get("/gpus", a.listGPUs)
			r.Get("/dgpus", a.listDGPUs)

			// AI helper.
			r.Get("/ai/configs", a.listAIConfigs)
			r.Get("/ai/presets", a.aiPresets)
			r.Post("/ai/configs", a.createAIConfig)
			// The connection test changes nothing, so it is a POST to a verb
			// path rather than a resource write under {id}.
			r.Post("/ai/configs/test", a.testAIConfig)
			r.Patch("/ai/configs/{id}", a.updateAIConfig)
			r.Delete("/ai/configs/{id}", a.deleteAIConfig)
			r.Get("/ai/available", a.aiAvailable)
			r.Post("/ai/ask", a.aiAsk)
			r.Get("/ai/instances/{uuid}/findings", a.aiInstanceFindings)
			r.Get("/ai/models/{id}/fit", a.aiModelFit)

			// Playground stays inside management JWT auth. Its proxy may attach an
			// encrypted external-provider key, so it must never be mounted at /v1.
			r.Get("/playground/models", a.playgroundModels)
			r.Get("/playground/openapi.json", func(w http.ResponseWriter, req *http.Request) {
				if d.PlaygroundV1 == nil {
					http.NotFound(w, req)
					return
				}
				d.PlaygroundV1.ServeHTTP(w, req)
			})
			if d.PlaygroundV1 != nil {
				r.Handle("/playground/v1/*", a.withClaims(d.PlaygroundV1))
			}

			// Batches: the console's side of the Batch API. Anyone signed in reads
			// (batches.read_all sees every user's), an administrator writes.
			r.Get("/batches", a.listBatches)
			r.Post("/batches", a.createBatch)
			r.Get("/batches/dictionary", a.batchDictionary)
			r.Get("/batches/{id}", a.getBatch)
			r.Post("/batches/{id}/cancel", a.cancelBatch)
			r.Get("/batches/{id}/files/{kind}", a.downloadBatchFile)
		})
		// Last, so an extension cannot take a path the core serves; the
		// plugin routes after the compiled ones, whose namespaces keep
		// priority.
		a.mountExtensions(sub)
		a.mountDynamic(sub)
	})
	r.Get("/healthz", a.health)

	// SPA fallback for everything else.
	if d.UIHandler != nil {
		r.Handle("/*", d.UIHandler)
	}
	a.mux = r
	return r
}
