// Package app is the server assembly root: it wires config, store, bus, hub and
// the HTTP surface, and owns startup/graceful-shutdown.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/obsingest"
	"gpuworks.ai/gpuworks/internal/server/offlinepkg"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/proxy/storeplane"
	"gpuworks.ai/gpuworks/internal/version"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/selflog"
	"gpuworks.ai/gpuworks/internal/server/agentbin"
	"gpuworks.ai/gpuworks/internal/server/agentupgrade"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/batch"
	"gpuworks.ai/gpuworks/internal/server/batch/consoleapi"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/controller"
	"gpuworks.ai/gpuworks/internal/server/countlimit"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/expose"
	"gpuworks.ai/gpuworks/internal/server/healthcheck"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/leaderterm"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/opsstats"
	"gpuworks.ai/gpuworks/internal/server/outbound"
	"gpuworks.ai/gpuworks/internal/server/provider"
	_ "gpuworks.ai/gpuworks/internal/server/provider/all" // register drivers
	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/proxy"
	"gpuworks.ai/gpuworks/internal/server/recovery"
	"gpuworks.ai/gpuworks/internal/server/replicated"
	"gpuworks.ai/gpuworks/internal/server/schedactivity"
	"gpuworks.ai/gpuworks/internal/server/slurmsweep"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/webterm"
	"gpuworks.ai/gpuworks/internal/server/webui"
)

// App holds the assembled server.
type App struct {
	cfg           Config
	routes        http.Handler // the API router (RouteInventory)
	log           *slog.Logger
	store         *store.Store
	bus           *bus.Bus
	hub           *hub.Hub
	ctrl          *controller.Controller
	agentUpgrades *agentupgrade.Service
	obs           *observability
	ops           *opsstats.Service // usage analytics' long-term statistics
	sched         *schedactivity.Service
	// dataFileTenancy raises the tenancy records of this member's ux.db and
	// stats.db (readyDataFiles); the server settings raise them for the
	// tenant routes (ADR 0136 decision 11.6).
	dataFileTenancy func(version int) error
	recovery        *recovery.Recoverer
	// benchmarks admits queued benchmark runs and executes the server-origin
	// ones in the leader's terms (ADR 0124).
	benchmarks *benchexec.Executor
	// termStore is store for the leader-only workers: their calls made
	// without a context end with the term that runs them (terms).
	termStore *store.Store
	// terms names the leadership term running now (runLeaderTerm).
	terms leaderterm.Current
	// eventRetentionClock is the wall clock the event retention sweep reads
	// its cutoff from; nil is time.Now. A test sets it to a clock that is off.
	eventRetentionClock func() time.Time
	// proxyTrust is whom the public listeners trust to name a request's
	// client; a member forwarding a request resolves its client with it.
	proxyTrust *auth.ProxyTrust
	// proxyAcct is proxy request accounting (see accounting.go in the proxy
	// package).
	proxyAcct *proxy.Accountant
	proxy     *proxy.Proxy
	health    *healthcheck.Checker // the deployments' health checks
	cards     *cardHealth          // each card's checks and their failure records
	batches   *batch.Service       // the Batch API's executor and files
	telemetry *telemetryService    // the request trace export
	// bundles reaches the diagnostics collections the other members of a
	// control-plane cluster keep (diagnostics.PeerRouter).
	bundles *diagnostics.PeerRouter
	// replicated is the replicated settings this process keeps in memory,
	// followed together (package replicated).
	replicated *replicated.Group
	http       *http.Server
	// ln is created by Run instead of http.Server.ListenAndServe so tests can
	// bind an ephemeral port and discover the actual address through Addr.
	// trackingListener also lets shutdown close hijacked agent websocket
	// connections, which net/http otherwise leaves alive.
	lnMu sync.RWMutex
	lns  []*trackingListener
	// settings serves server.yaml to the API; restart cancels Run so the
	// service manager starts the process again.
	settings *serverSettings
	// lifetime separates the assembled resources from one cancellable Run.
	lifetime appLifetime
	// selfLog captures the server's own error-level slog records into the
	// logstore under source=server; nil disables the drain loop.
	selfLog         *selflog.Collector
	usage           *usageReporter        // daily improvement report
	notices         *noticeService        // console bell
	syncMarketplace func(context.Context) // only on opted-in standalone servers
	// debugSessions runs the debug sessions; nil when the server has no
	// debug tee. Its debug_session worker ends a session with the term.
	debugSessions *diagnostics.Manager
	// scaleReplicas sets a deployment's replica count as the API does
	// (planning.Scaling, which the handlers share), for the scheduling
	// automation's replica schedules.
	scaleReplicas func(deploymentID uint, role string, replicas int) error
	// ext is what the extension modules registered (extension_start.go).
	ext *extensionSet
	// counts counts what each tenant holds against the count limits
	// (count_limits.go).
	counts *countlimit.Counter
	// termTrace is told when each leader-only worker of a leadership term
	// starts and stops (business_workers.go); tests set it, production
	// leaves it nil.
	termTrace leaderterm.Trace
	// wake is the gateway's and the placement waits' wake demand, set once
	// per generation and forwarded to the running term's automation.
	wake                         *termWake
	importLegacyProviderHostKeys func() error
	// ha is the replicated control plane's part of this member's lifecycle
	// (ha_runtime.go); nil on a single-node server. memberState is the
	// state that lifecycle keeps on the App.
	ha haRuntime
	memberState
	// slurmSweep removes the Slurm nodes that left their cluster, asking the
	// cloud about the nodes of entries made from a cloud cluster.
	slurmSweep    *slurmsweep.Sweeper
	catalogReplay catalogReplayState
}

// New builds the server from config.
func New(cfg Config, log *slog.Logger) (*App, error) {
	cfg = normalizeRuntimeConfig(cfg)
	// An entry list that cannot be used stops the server before anything
	// is opened (ADR 0117 decision 5).
	if _, err := cfg.proxyEntries(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, err
	}
	// Validate release artifacts before opening stores: a failed upgrade must
	// leave even ancillary databases readable by the previous server.
	agents, err := agentbin.PrepareForServer(cfg.DataDir, log)
	if err != nil {
		return nil, fmt.Errorf("prepare embedded agents: %w", err)
	}
	cfg.agents = agents
	// Derive the DB path from the (possibly overridden) data dir when unset.
	if cfg.DBPath == "" {
		cfg.DBPath = filepath.Join(cfg.DataDir, "gpuworks.db")
	}
	b := bus.New()
	// A member of a replicated control plane whose business is still closed
	// has no store to assemble on yet; it serves through its own lifecycle.
	if closed, err := openClosedMember(cfg, b, log); closed != nil || err != nil {
		return closed, err
	}
	st, master, ha, err := openServeStore(cfg, b, log)
	if err != nil {
		return nil, err
	}
	return assembleBusiness(cfg, log, b, st, master, ha)
}

// assembleBusiness builds the business server on an open store. It owns st
// and ha from the call on: a failure closes both.
func assembleBusiness(cfg Config, log *slog.Logger, b *bus.Bus, st *store.Store, master string, ha haRuntime) (a *App, err error) {
	a = &App{cfg: cfg, log: log, store: st, bus: b, selfLog: cfg.SelfLog, ha: ha}
	// The replicated settings this process keeps in memory, followed
	// together by every member (replicated_settings_follow).
	a.replicated = replicated.NewGroup(log)
	// The leader-only workers' calls made without a context end with their
	// term, after the term's final-write limit (ADR 0109 decision 2).
	a.terms.Grace = termFinalWriteFor(cluster.ProcessStorageTier())
	a.termStore = st.WithTermContext(a.terms.Context)
	defer func(built *App) {
		if err != nil {
			_ = built.Close()
		}
	}(a)
	// The node lists, the dashboard and the monitor share one snapshot of the
	// fleet instead of each reading every node and card per request.
	st.EnableFleetNodeSnapshot(nil)
	catalogPackages, err := packages.New(filepath.Join(cfg.DataDir, "catalog-packages"))
	if err != nil {
		return nil, err
	}
	// A business generation of a cluster member starts on a database and on
	// package files the cluster already serves from: the steps that rewrite
	// them belong to the start of a server that owns its store, and the
	// once-per-database ones to the leader's term (databaseSteps).
	generation := ha != nil && ha.generation()
	if err := applyAssemblyState(cfg, st, catalogPackages, generation, log); err != nil {
		return nil, err
	}
	// One network service for every component, so they all resolve against
	// the same catalog: every network declared in the store.
	networks := network.New(st, network.StoreCatalog{Store: st})
	readPrivateHosts := privateHostPermissions(cfg, log)
	// A cluster member takes the business settings of server.yaml from the
	// replicated database, the outbound policy included (ADR 0120 decision 6).
	memberSettings := clusterServerSettings(cfg, a.replicated, st, ha, log)
	if memberSettings != nil {
		readPrivateHosts = memberSettings.PrivateHosts
	}
	h, imgTransfer, err := newPolicyHub(st, log, cfg.PeerRelay, networks, readPrivateHosts)
	if err != nil {
		return nil, err
	}
	if ha != nil && ha.clusterMember() {
		// A member checks every data lane that reached it directly, however
		// the session's control connection came (ADR 0110 decision 10.8); a
		// single server leaves it to the keepalive.
		h.SetClusterMember()
	}
	proxies, invalidProxies := publicProxyTrust(cfg)
	for _, raw := range invalidProxies {
		log.Warn("invalid trusted proxy, ignored", "value", raw)
	}
	h.SetProxyTrust(proxies)
	a.proxyTrust = proxies
	modelLogoDir := filepath.Join(cfg.DataDir, "model-logos")
	if err := os.MkdirAll(modelLogoDir, 0o755); err != nil {
		return nil, err
	}
	if !generation {
		catalogPackages.PruneUnreferenced(context.Background(), st, log)
		// No logo writer runs before the first generation's handlers.
		if err := modelmeta.RemoveStrayLogoTemporaries(modelLogoDir); err != nil {
			log.Warn("stray temporary model logo files were not removed", "err", err)
		}
	}
	h.SetRuntimeAssetLoader(func(packageDigest, modelID, file string) ([]byte, error) {
		return catalogPackages.ReadAsset(strings.ToLower(strings.TrimSpace(packageDigest)), modelID, file)
	})
	if !generation {
		deploy.SetDefaultImage(deploy.EngineVLLM, cfg.VLLMImage)
	}
	// The controller and the automation's scaling resolve networks in the
	// leader's terms: through the term store, as the rest of their reads.
	termNetworks := network.New(a.termStore, network.StoreCatalog{Store: a.termStore})
	ctrl := controller.New(a.termStore, imgTransfer.ControllerHub(h), log, controller.WithNetworks(termNetworks), controller.WithEnginePorts(cfg.EnginePorts.Start, cfg.EnginePorts.End))
	if ha != nil && ha.clusterMember() {
		ctrl.Orders().RequireTerm()
	}
	h.SetEnginePorts(ctrl.EnginePorts)
	px := proxy.New(storeplane.New(st), networks, storeplane.Tunnels(h), log, cfg.ProxyMaxBodyBytes)
	a.proxy = px

	// Credential encryption for cloud providers (master secret persisted in data dir).
	box, err := auth.NewSecretbox(master)
	if err != nil {
		return nil, err
	}
	st.SetSecretbox(box)
	if !generation {
		// The network settings' proxies become proxy entries once the key that
		// seals their passwords is there; until that succeeds they stay put.
		if err := st.CarryOverNetworkProxies(); err != nil {
			log.Warn("carry the network settings' proxies over to the pull settings", "err", err)
		}
		ensurePlatformSSHKey(st, log)
	}
	warnUnmanagedStoragePaths(st, cfg.StorageProbeRoots, log)
	jwtSigner, err := auth.NewTokenSigner(master, 24*time.Hour)
	if err != nil {
		return nil, err
	}
	if ha != nil {
		if err := ha.assemble(a, jwtSigner, catalogPackages); err != nil {
			return nil, err
		}
	}
	provSvc := provider.NewService(st, box)
	provSvc.SetDataDir(cfg.DataDir)
	termProvSvc := provSvc.WithStore(a.termStore)

	ctrl.Configure(controller.WithLaunchGates(controller.LaunchGates{InferenceNode: termProvSvc, Counts: a.countLimits()}))
	// Metrics + logs stores, wired to the hub ingest sinks.
	obs, err := openObservability(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	a.obs = obs
	obs.reachMembers(a)
	ctrl.Configure(controller.WithInstanceViews(clusterDrainProbe(px, ha), obs))
	diag := newDiagnostics(cfg, st, a.termStore, h, obs, px, a.memberBundles(), log)
	if m, ok := diag.(*diagnostics.Manager); ok {
		a.debugSessions = m
	}
	obs.SetDeploymentResolver(obsingest.WrapDeploymentLookup(func(instanceUUID string) (uint, error) {
		inst, err := st.InstanceByUUID(instanceUUID)
		if err != nil {
			return 0, err
		}
		return inst.DeploymentID, nil
	}, store.ErrNotFound))
	h.SetSinks(func(instanceUUID string, samples []proto.MetricSample) {
		obs.IngestMetrics(instanceUUID, samples)
		px.ObserveEngineMetrics(samples)
	}, obs.IngestLogs)
	h.SetLogIngestWait(obs.IngestLogsWait)
	materials := a.dataMaterials(ha, catalogPackages)
	h.SetBenchmarkDetailSink(newAgentBenchmarkDetailSink(filepath.Join(cfg.DataDir, "benchmark-artifacts"), st, materials, log))

	// Proxy request accounting (plan-9-18-monitor-center.md §4.3): counts
	// completed /v1 requests per deployment+class and flushes to tsdb every
	// 10s through the same ingest path agent-reported metrics use.
	acct := proxy.NewAccountant(proxyMetricsSink(obs), log)
	px.SetAccountant(acct)
	if err := a.openRequestSinks(readPrivateHosts); err != nil {
		return nil, err
	}
	ops, telemetry := a.ops, a.telemetry

	ai := newAIService(st, obs, box, h.Online)
	ai.log = log
	ai.readPrivateHosts = readPrivateHosts
	health := healthcheck.New(healthSource{store: a.termStore}, healthSender{proxy: px}, healthSender{proxy: px}).WithMemberID(func() uint64 { return uint64(a.localMemberID()) })
	// The deployment and instance lists, the dashboard, the monitor and the
	// batches' model list share one snapshot of every deployment and instance.
	lists := deployment.NewListsWithConnections(st, modelPreparation{h, ctrl}, nil, h.Online)
	batches := batch.New(a.termStore.BatchRepo(), consoleapi.NewSender(px), batch.Config{Dir: filepath.Join(cfg.DataDir, "batch-files"), APIRepo: st.BatchRepo(), Models: deployment.NewBatchModels(st, modelPreparation{h, ctrl}, lists), PriorityClasses: st.BatchRepo().PriorityClassExists, Log: log,
		// A cluster member holds a batch whose upload landed on another member.
		FilesElsewhere: ha != nil, Materials: materials, FinalCheckpoint: termFinalWriteFor(cluster.ProcessStorageTier())})
	monSvc := newMonitorAPIServiceOn(lists, st, nil, obs.fan, nil, newRequestSource(st, px.LiveRequests, obs.fan), health.Health, modelPreparation{h, ctrl}, h.Online)

	a.hub, a.ctrl, a.proxyAcct, a.health, a.batches = h, ctrl, acct, health, batches
	// The gateway holds requests for sleeping deployments for the whole
	// generation; a term's automation wakes them (term_wake.go).
	a.wake = &termWake{}
	px.SetWakeDemand(a.wake.demand)
	ctrl.PlacementWaits().OnWait(a.wake.demand)
	a.slurmSweep = newSlurmSweep(log, a.termStore, termProvSvc)
	var restart func()
	if cfg.SelfRestart {
		restart = a.requestRestart
	}
	a.settings = newServerSettings(cfg, restart, st.SnapshotTo)
	a.configureServerSettings(st, ha, memberSettings, termProvSvc, readPrivateHosts, master)
	outside := outsideSources(st, readPrivateHosts, cfg.Distribution, cfg.OutsideTransport)
	outside.Marketplace = a.configuredMarketplace(st, catalogPackages, generation, readPrivateHosts)
	a.usage, a.notices = newImprovementProgram(st, a.termStore, obs.fan, a.settings, outside.Channel, log, h.SessionCount)
	h.SetUsageCounters(a.usage.Counters())
	if a.cards, err = newCardHealth(log, a.termStore, h); err != nil {
		return nil, err
	}

	dlDir := filepath.Join(cfg.DataDir, "dl")
	_ = os.MkdirAll(dlDir, 0o755)
	readAgent := func(name string) ([]byte, error) { return cfg.agents.Read(dlDir, name) }
	provSvc.SetAgentBinaryReader(readAgent)
	termProvSvc.SetAgentBinaryReader(readAgent)
	a.agentUpgrades, err = newAgentUpgrades(st, a.termStore, h, px, cfg.DataDir, cfg.agents, ha != nil && ha.clusterMember(), log)
	if err != nil {
		return nil, err
	}

	sshHostKeys, err := provision.NewFileHostKeyStore(filepath.Join(cfg.DataDir, "ssh-hostkeys.json"))
	if err != nil {
		return nil, err
	}
	nodePrechecker := provision.NewSSHPrechecker()
	nodePrechecker.HostKeys = sshHostKeys
	nodeInstaller := provision.NewSSHInstaller(readAgent)
	nodeInstaller.HostKeys = sshHostKeys
	nodeInstaller.UdockerBundleSource = cfg.UdockerBundleSource
	provision.SetSSHProxy(cfg.SSHProxy)
	provSvc.ConfigureDrivers(nodeInstaller)
	termProvSvc.ConfigureDrivers(nodeInstaller)
	a.setupLegacyProviderHostKeys(provSvc, termProvSvc, generation)
	recoverer := recovery.New(a.termStore.RecoveryRepo(), h, termProvSvc, nodeInstaller, log, recovery.Config{
		Enabled: cfg.RecoveryEnabled, GracePeriod: cfg.RecoveryGracePeriod,
		InitialInterval: cfg.RecoveryInitialInterval, BackoffMultiplier: cfg.RecoveryBackoffMultiplier,
		MaxInterval: cfg.RecoveryMaxInterval, RestartWait: cfg.RecoveryRestartWait,
	}).WithAPI(st.RecoveryRepo(), provSvc)
	a.recovery = recoverer

	artifactDir := filepath.Join(cfg.DataDir, "benchmark-artifacts")
	tokenizers := a.benchmarkTokenizers(artifactDir, materials)
	a.benchmarks = newBenchmarkExecutor(a.termStore, b, h, box, tokenizers, materials, obs.IngestMetrics, readPrivateHosts, a.settings.LoopbackURL, api.GatewayCredentialCheck(a.termStore, jwtSigner), log)
	metadataClient := &http.Client{Transport: outbound.TransportWithPrivateHosts(func() (proto.NetworkConfig, error) { return planning.ControlPlaneNetwork(st) }, readPrivateHosts)}
	apiDeps := api.Deps{
		NodeDoctor: newNodeDoctor(st, h, nodeInstaller),

		Store:          st,
		Bus:            b,
		Log:            log,
		Health:         api.HealthHooks{SessionCount: h.SessionCount, MemberAnswers: a.memberHealthAnswers(), LeaderTermSince: a.leaderTermSince(), ClusterClock: a.memberClusterClock(), WatchLeaderStream: a.watchLeaderEventStream()},
		AgentConnect:   h.ServeWS,
		InstallSh:      a.installHandler(),
		RecentRejects:  func() []dto.AgentReject { return agentRejectDTOs(h.RecentRejects()) },
		AgentUpgrades:  api.AgentUpgradeHooks{Service: agentUpgradeAPI{service: a.agentUpgrades}, Errors: a.agentUpgrades.UpgradeErrors},
		UIHandler:      withDL(cfg.agents.Handler(dlDir), offlinepkg.NewServer(filepath.Join(cfg.DataDir, "offline"), version.String(), readAgent), webui.HandlerFS(cfg.Extensions.ui()), a.agentUpgrades.DownloadBinary),
		Online:         h.Online,
		Orders:         ctrl.Orders(),
		KickNode:       h.Kick,
		NodeSync:       h,
		CallNode:       h.CallNode,
		ModelTransfers: ctrl.Transfers().WithAPI(st, networks),
		PeerSync: api.PeerSyncHooks{
			SyncImageWithRate: imgTransfer.SyncImageFromRateForRequest,
			ProbeImage:        imgTransfer.ProbeImagePath,
			ProbeImageResult:  imgTransfer.ProbeImagePathResult,
			RetryImage:        imgTransfer.RetryImageSyncForRequest,
		},
		Preparation: modelPreparation{h, ctrl},
		Lists:       lists,
		NodeRuntime: h,
		Outside:     outside,
		ImageFetch: api.ImageFetchHooks{
			Pull:   imgTransfer.PullImageForRequest,
			Cancel: imgTransfer.CancelImageTransfer,
			Remove: imgTransfer.RemoveImageFromNode,
		},
		InspectImage:             imgTransfer.InspectImage,
		ImageExists:              imgTransfer.ImageExists,
		CatalogPackages:          catalogPackages,
		ModelLogos:               modelLogoHooks(modelLogoDir, materials),
		ForgetInitialCredentials: forgetInitialCredentials(cfg),
		FetchModelMeta: func(ctx context.Context, source, repo, revision, subfolder string, candidates []string) (*modelmeta.Meta, error) {
			return modelmeta.FetchFrom(ctx, source, repo, revision, subfolder, candidates, metadataClient, planning.ModelLogins(st))
		},
		ServerDialAgent:    h.DialAgentWithSecret,
		NodeStreams:        peerTransferStreams{h},
		OpenTerminal:       h.OpenTerminal,
		NodeCaps:           h.NodeCaps,
		Terminal:           webterm.New(st.WebTermRepo()),
		Gateway:            api.GatewayState{WakeHeld: wakeHeldBy(px), PlaygroundFilter: storeplane.PlaygroundFilter(px.PlaygroundFilter)},
		ProxyV1:            dataPlane(px.ModelsHandler(), px.KeyHandler(), batches.V1Handler(consoleapi.GatewayAuth(px, store.ClassifyBatchAuthError, a.ActionRestrictions)), px.Handler()),
		Batches:            consoleapi.New(batches),
		PlaygroundV1:       px.PlaygroundHandler(box),
		NodePrecheck:       nodePrechecker,
		NodeInstaller:      connectionInstaller(nodeInstaller, cfg.DataDir),
		Providers:          provSvc,
		Networks:           networks,
		Server:             a.settings,
		MetricsQuery:       obs.queryMetrics,
		MetricsLatest:      obs.latestMetrics,
		MetricsIngest:      obs.IngestMetrics,
		LogsSearch:         obs.searchLogs,
		LogsContext:        obs.contextLogs,
		LogsHistogram:      obs.histogramLogs,
		Monitor:            monitorService{monSvc},
		Telemetry:          telemetry,
		Analytics:          newAnalyticsAPI(ops, st, obs, cfg.DataDir),
		SchedulingActivity: a.sched,
		CardHealth:         a.cards,
		Experience:         memberExperience(cfg, ha, log),
		UsageReport:        a.usage,
		Notices:            a.notices,
		AI:                 ai,
		CatalogTemplates:   catalogTemplates{store: st, probe: templateProbe(px), packages: catalogPackages, log: log},
		AuthSigner:         jwtSigner,
		AISecretbox:        box,
		Benchmarks:         api.BenchmarkHooks{ArtifactDir: artifactDir, Tokenizers: tokenizers, Executions: a.benchmarks, FetchDetail: benchmarkDetailFetcher(materials)},
		Recovery:           recoveryProbe{recoverer},
		Diagnostics:        diag,
	}
	if err := startExtensions(cfg, a, master, &apiDeps); err != nil {
		return nil, err
	}
	// Every background loop has a placement before any runs.
	if _, err := a.businessWorkerPlan(); err != nil {
		return nil, fmt.Errorf("background workers: %w", err)
	}
	handler := a.apiRouter(apiDeps, cfg.sessionPolicy(proxies))
	// Only the automation, a leader-only worker, scales through this.
	a.scaleReplicas = planning.Scaling{Store: a.termStore, Resolve: termNetworks.Resolve, Online: h.Online, UCXNetlinkHang: h.UCXNetlinkHang, Scheduling: true}.ScaleScheduled
	handler = businessChain(proxies, log, cfg.DataDir, cfg.experienceGuard(handler))
	handler = publicHandler(handler, a.memberHandler, notServedAnswer(proxies, log, cfg.DataDir), generation)

	// No read/write timeouts: the agent WS and SSE are long-lived. The WS
	// route bypasses these via hijacking; SSE flushes keepalives.
	a.http = &http.Server{Handler: handler}
	return a, nil
}

// Run starts the HTTP server and background loops, blocking until ctx is done.
func (a *App) Run(ctx context.Context) error {
	ctx, finish, err := a.lifetime.begin(ctx)
	if err != nil {
		return err
	}
	defer finish()
	if handled, err := a.runClosedMember(ctx); handled {
		return err
	}
	tlsConfig, err := a.cfg.listenerTLS()
	if err != nil {
		return err
	}
	// Bind before starting any background loops. This makes a failed bind a
	// synchronous startup error and, for Addr :0, publishes the real port before
	// the first agent is started by an in-process harness.
	lns, err := a.listenPublic()
	if err != nil {
		return err
	}
	a.lnMu.Lock()
	if a.lns != nil {
		a.lnMu.Unlock()
		closeAll(lns)
		return errors.New("server app already running")
	}
	// net/http marks a Server as permanently shut down after Shutdown. Build a
	// fresh wrapper on every Run so a test harness (and an embeddable caller)
	// can restart the same assembled app on its existing store and handler.
	handler := a.http.Handler
	tracked, waitRequests := trackRunRequests(ctx, handler)
	httpServer := &http.Server{Handler: tracked, ConnContext: connFunctions, TLSConfig: tlsConfig}
	a.http = httpServer
	defer func() { a.http.Handler = handler }()
	a.lns = lns
	a.lnMu.Unlock()
	a.hub.StartSessions()
	a.proxy.Start()
	defer a.proxy.Close()
	defer func() {
		closeAll(lns)
		a.lnMu.Lock()
		a.lns = nil
		a.lnMu.Unlock()
	}()
	// A member's own listeners and control loops come up before any business
	// loop; one that cannot start fails Run like a failed bind.
	errc := make(chan error, len(lns)+1)
	stopMember, err := a.startMember(ctx, errc)
	if err != nil {
		a.hub.StopSessions()
		// A stop that arrives while the member is starting is the ordinary
		// end of Run, as it is once the server is listening.
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return nil
		}
		return err
	}
	defer stopMember()

	// The public entry point's connector service (`gpuworks expose`) runs on
	// its own and forwards to what this server really bound.
	if err := expose.RecordServerOrigin(a.cfg.DataDir, exposeOrigin(lns)); err != nil {
		a.log.Warn("cannot record the listening address for `gpuworks expose`", "err", err)
	}
	workers := a.startBusinessWorkers(ctx)

	var serving backgroundGroup
	defer serving.wait()
	for _, ln := range lns {
		serving.start(func() {
			a.log.Info("server listening", "addr", ln.Addr().String(), "functions", ln.functions)
			var err error
			if tlsConfig != nil && publicTLSListener(ln) {
				err = httpServer.ServeTLS(ln, "", "")
			} else {
				err = httpServer.Serve(ln)
			}
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		})
	}

	select {
	case <-ctx.Done():
		a.log.Info("shutting down")
		err = nil
	case err = <-errc:
	}
	a.lifetime.stop()
	a.stopRun(lns, waitRequests, workers)
	return err
}
