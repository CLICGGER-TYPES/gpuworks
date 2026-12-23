package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/community"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/lifecycle"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/webterm"
)

// Deps are the collaborators the API needs.
// ImageFetchHooks are the two node-side image operations the API needs: start
// fetching an image onto a node, and stop a transfer that is already running.
type ImageFetchHooks struct {
	Pull   func(ctx context.Context, imageID uint, nodeUUID string, fetch imagecatalog.FetchRequest) (*store.ImageNode, error)
	Cancel func(ctx context.Context, imageID uint, nodeUUID string) (*store.ImageNode, error)
	Remove func(ctx context.Context, imageID uint, nodeUUID string) (*store.ImageNode, error)
}

// CommunityMarketplace verifies operator-selected sources before any
// catalog change. No handler controls which servers or keys to trust.
type CommunityMarketplace interface {
	deployment.Verifier
	AnnotateCopies(context.Context, []dto.CommunityCopy)
	ReadOriginal(ctx context.Context, copy *dto.CommunityCopy, raw []byte) error
	OnlineEnabled() bool
	ResolveLink(raw []byte) (dto.CommunityRelease, error)
	CatalogPage(context.Context, dto.CommunityCatalogQuery, dto.CommunityCatalogAccess) (dto.CommunityCatalogPage, error)
	PlanDetail(context.Context, dto.CommunityRelease, dto.CommunityCatalogAccess) (dto.CommunityResolvedDetail, error)
	ListPlans(context.Context, string, string) (dto.CommunityPlans, error)
	PreviewOnline(ctx context.Context, account, tenant uint, ref dto.CommunityRelease, access dto.CommunityCatalogAccess) (dto.CommunityPreview, int64, error)
	PreviewFile(ctx context.Context, account, tenant uint, canDeploy bool, raw []byte) (dto.CommunityPreview, int64, error)
	ConfirmOnline(ctx context.Context, account, tenant uint, access dto.CommunityCatalogAccess, key, etag string, metadata []byte, write sync.Locker) (dto.CommunityImportResult, error)
	ConfirmFile(ctx context.Context, account, tenant uint, canDeploy bool, key, etag string, metadata, raw []byte) (dto.CommunityImportResult, error)
}

// OutsideSources are what the API reads from outside the installation: the
// community registries the image page lists tags from, and the distribution
// channel the update checks read (ADR 0040). A nil Community uses a shared
// default browser; a nil Channel reads the community edition's channel (the
// built-in sources with the built-in keys): the app always passes its
// edition's. Which channel is read is the server's setting (ServerSettings).
type OutsideSources struct {
	Marketplace       CommunityMarketplace
	AllowPrivateHosts []string
	Community         *community.Browser
	Channel           *distribution.Client
}

var (
	defaultCommunityBrowser = community.NewBrowser(nil)
	defaultChannelClient    = distribution.Community().Client(nil)
)

func (s OutsideSources) community() *community.Browser {
	if s.Community != nil {
		return s.Community
	}
	return defaultCommunityBrowser
}

func (s OutsideSources) channel() *distribution.Client {
	if s.Channel != nil {
		return s.Channel
	}
	return defaultChannelClient
}

// NodeStreams are the hub's on-demand byte streams from a node's agent. The api
// layer stays unaware of hub and yamux: each method returns the stream (a
// net.Conn) positioned after its header, and the caller closes it.
//
// They share one Deps field rather than one field each — the same grouping
// MonitorService uses — so adding a stream kind costs an interface method
// instead of another entry in the god struct; see scripts/arch-constraints.md's
// api_deps_fields entry.
type NodeStreams interface {
	// OpenLogtail follows a container's logs (ref = instance uuid). ctx bounds
	// a detached data lane's wait for reattachment.
	OpenLogtail(ctx context.Context, nodeUUID, ref string) (net.Conn, error)
	// OpenLargeFileRead reads one bounded file (absolute path on the node). It
	// needs an attached data lane and fails rather than falling back to ctrl
	// or waiting for one to reattach.
	OpenLargeFileRead(ctx context.Context, nodeUUID, path string) (net.Conn, error)
	// DataLaneAttached reports whether a node's data lane is attached now.
	DataLaneAttached(nodeUUID string) bool
	// AwaitDataLane waits up to the hub's data-lane reattach budget (bounded
	// by ctx) for nodeUUID to have a live session with an attached data lane.
	// It never falls back to ctrl (ADR 0024).
	AwaitDataLane(ctx context.Context, nodeUUID string) error
	// UploadStorageFile sends body on a storage.upload stream (hdr names the
	// storage, target, staging, size, extraction) and returns the agent's
	// verdict. The stream is half-closed only when body ends cleanly; a body
	// error or ctx ending resets it. An error is a transport failure.
	UploadStorageFile(ctx context.Context, nodeUUID string, hdr proto.StreamHeader, body io.Reader) (proto.StorageFilesStatus, error)
	// OpenStorageDownload opens a storage.download stream and reads the
	// agent's head. A refusal is a head with Code set and a nil body;
	// otherwise the caller reads the bytes and closes the body.
	OpenStorageDownload(ctx context.Context, nodeUUID string, hdr proto.StreamHeader) (proto.StorageDownloadHead, io.ReadCloser, error)
}

type NodeDoctor interface {
	Diagnose(context.Context, string, bool) (diagnostics.DoctorReport, error)
}

// GatewayState provides the live gateway observations used by the catalog
// and scheduling overview.
type GatewayState struct {
	WakeHeld         func() map[uint]int
	PlaygroundFilter func() func(*store.Deployment, []store.Instance) []store.Instance
}

type Deps struct {
	NodeDoctor NodeDoctor

	Store         *store.Store
	Bus           *bus.Bus
	Log           *slog.Logger
	Health        HealthHooks
	AgentConnect  http.HandlerFunc // hub.ServeWS
	InstallSh     http.HandlerFunc // install script
	RecentRejects func() []dto.AgentReject
	AgentUpgrades AgentUpgradeHooks
	UIHandler     http.Handler // embedded SPA (may be nil in dev)

	// Orders is the server's sleep and wake order lock and the placement
	// hints a scale-up names (the controller's); a handler built without one
	// keeps its own (apiHandlers.orders).
	Orders *lifecycle.Orders

	// Hub integration.
	Online   func(uuid string) bool
	Gateway  GatewayState
	KickNode func(uuid string)
	NodeSync NodeSync
	CallNode func(ctx context.Context, uuid, method string, params any) (json.RawMessage, error)
	// ModelTransfers are the model file transfers an operator asks for
	// (the controller's); nil answers that model sync is not configured.
	ModelTransfers ModelTransfers
	PeerSync       PeerSyncHooks
	// Preparation is model preparation as the hub and the controller hold it.
	Preparation deployment.ModelPreparation
	// Lists is the server's shared snapshot of every deployment and instance
	// the deployment and instance lists read; nil reads them per request.
	Lists *deployment.Lists
	// NodeRuntime reads and restarts a node's container runtime daemon.
	NodeRuntime     NodeRuntimeHooks
	ImageFetch      ImageFetchHooks
	Outside         OutsideSources
	InspectImage    func(ctx context.Context, imageID uint, nodeUUID string) (proto.ImageInspectResult, error)
	ImageExists     func(ctx context.Context, ref, nodeUUID string) (bool, error)
	CatalogPackages *packages.Store
	ModelLogos      ModelLogoHooks
	// ForgetInitialCredentials removes the install-time admin credentials
	// file once the account it records has changed its password.
	ForgetInitialCredentials func(username string) error
	// FetchModelMeta reads a model's metadata from the first of candidates
	// that serves it (modelmeta.FetchFrom); fetchModelMeta gives the
	// candidates.
	FetchModelMeta  func(ctx context.Context, source, repo, revision, subfolder string, candidates []string) (*modelmeta.Meta, error)
	ServerDialAgent func(ctx context.Context, addr, secret string) error
	NodeStreams     NodeStreams

	// Web terminal. OpenTerminal mirrors NodeStreams.OpenLogtail: the api layer
	// stays unaware of hub and yamux. Terminal owns admission and audit;
	// NodeCaps lets the handler refuse agents that predate webterm with a clear
	// message.
	OpenTerminal func(nodeUUID, target, ref string, rows, cols uint16, graceSec int) (net.Conn, error)
	NodeCaps     func(nodeUUID string) []string
	Terminal     *webterm.Manager
	ProxyV1      http.Handler // /v1/* data plane: models, the OpenAI-compatible files and batches, and the model requests
	PlaygroundV1 http.Handler // authenticated internal proxy, no platform API key
	// Batches is the Batch API's console side (batches.go); nil answers 404.
	Batches       BatchService
	NodePrecheck  provision.Prechecker
	NodeInstaller provision.Installer
	Recovery      interface {
		Trigger(context.Context, string) (dto.NodeRecoveryOutcome, error)
	}

	// Cloud providers.
	Providers *provider.Service
	// Networks resolves node networks and applies network changes; nil reads
	// every declared network from Store.
	Networks *network.Service
	// Server is the machine-level configuration (server.yaml): listen
	// addresses and restart.
	Server ServerSettings

	// Metrics + logs. Decoupled from the tsdb/logstore packages via callbacks.
	// On a control-plane cluster MetricsQuery, LogsSearch, LogsContext and
	// LogsHistogram read every member's part and say which members they
	// cover (ADR 0120 decision 4.2).
	MetricsQuery func(ctx context.Context, metric string, matchers map[string]string, startMS, endMS, stepMS int64) (MetricsAnswer, error)
	// MetricsLatest accepts an optional inclusive upper bound, applied before
	// selecting the latest sample for each series.
	MetricsLatest func(metric string, matchers map[string]string, sinceMS int64, asOfMS ...int64) ([]MetricLatest, error)
	MetricsIngest func(node string, samples []proto.MetricSample)
	LogsSearch    func(ctx context.Context, filter LogsFilter) (LogsPage, error)
	LogsContext   func(ctx context.Context, anchor LogsAnchor) (LogsWindow, error)
	LogsHistogram func(ctx context.Context, filter LogsFilter, bucketMS int64) (LogsBuckets, error)
	// Monitor serves /monitor/overview, /monitor/deployments/{id} and
	// /monitor/series. One field of a small interface (rather than three
	// separate callbacks) keeps api_deps_fields at 51 instead of 53; see
	// scripts/arch-constraints.md's api_deps_fields entry for why 51 replaces
	// this struct's previous limit of 50.
	Monitor MonitorService
	// Telemetry is the export of the gateway's request traces to an
	// OpenTelemetry collector (telemetry_export.go); nil answers 404.
	Telemetry TelemetryService

	// UsageReport is the user experience improvement program's daily report
	// (usage_report.go); Notices the console's notice bell. Nil serves an
	// installation that reports nothing and has no notices.
	UsageReport UsageReport
	// Diagnostics runs debug sessions and diagnostics collections; nil
	// answers DIAGNOSTICS_UNAVAILABLE.
	Diagnostics Diagnostics
	Notices     Notices

	// Analytics is usage analytics: the data retention every store is
	// kept under (analytics.go). Nil answers 404.
	Analytics Analytics
	// SchedulingActivity is the scheduling activity's rollups
	// (scheduling_activity.go): the activity route, the sharing stats and
	// the node timelines' counts read it. Nil answers those 404.
	SchedulingActivity SchedulingActivity
	// CardHealth is each card's checks and their failure records
	// (card_health.go). Nil answers those routes 404.
	CardHealth CardHealth
	// Experience is the experience environment beside the server
	// (experience.go). Nil answers 404: the environment's own console, or a
	// harness.
	Experience Experience

	// AI serves /ai/available, /ai/ask and the LLM-free findings and fit
	// reads. Nil means no AI service is wired: available reports false.
	AI AIService
	// CatalogTemplates saves a running deployment as an inference template
	// (deployments_catalog_template.go). Nil answers 404.
	CatalogTemplates CatalogTemplates
	// Extensions are what a separately built server adds: routes under
	// /api/v1/x/<name>/, the feature gate they answer to, and the console's
	// menu entries and banners (extension.go). The zero value adds nothing.
	Extensions ExtensionDeps

	// Management-plane authentication. Data-plane /v1 uses API keys separately.
	AuthSigner  *auth.TokenSigner
	AISecretbox *auth.Secretbox
	Benchmarks  BenchmarkHooks
}

// BenchmarkHooks are what the benchmark routes use besides the store.
type BenchmarkHooks struct {
	// ArtifactDir holds tokenizers, imported datasets and per-request
	// detail; empty refuses what needs it.
	ArtifactDir string
	// Tokenizers stores uploaded and fetched tokenizers in ArtifactDir and
	// resolves the references runs name (ADR 0120 decision 2); the routes
	// use ArtifactDir as its directory. Its zero value has no other member to
	// tell or fetch from, as on a single server.
	Tokenizers benchexec.TokenizerFiles
	// Executions stops a server-origin run this member's leader term is
	// executing (benchexec.Executor). Nil: this server executes none.
	Executions BenchmarkExecutions
	// FetchDetail brings a published per-request detail file to path on a
	// cluster member when it is not on disk yet (ADR 0148 decision 5).
	// Returns messages.MaterialNotOnThisMember when no holder answers.
	// Nil on a single server.
	FetchDetail func(ctx context.Context, name, digest, path string) error
}

// ModelLogoHooks stores and fetches content-addressed model logo files under
// Dir, calling Keep on writes and Fetch on misses on a cluster member
// (ADR 0148 decision 5).
type ModelLogoHooks struct {
	Dir   string
	Keep  func(ctx context.Context, digest, path string, size int64) error
	Fetch func(ctx context.Context, digest, path string) error
}

// BenchmarkExecutions is what a cancellation asks of the server-side
// executor: stop the run if this member executes it, and wait.
type BenchmarkExecutions interface {
	Cancel(id uint) error
}

// HealthHooks are what /healthz and /api/v1/healthz read besides the store.
type HealthHooks struct {
	// SessionCount is the agent connections this process holds (the hub).
	SessionCount func() int
	// MemberAnswers is what a control-plane cluster member says of itself on
	// the authenticated /api/v1/healthz; nil on a server that is no member.
	MemberAnswers func(context.Context) dto.MemberAnswers
	// LeaderTermSince is when this control-plane cluster member's current
	// leadership term began (zero outside a term, nil on a single server), for
	// reads answered from process memory (ADR 0120 decision 8).
	LeaderTermSince func() time.Time
	// ClusterClock returns this member's best estimate of the cluster leader's
	// UTC wall clock for evaluating replicated credential lifetimes on local
	// routes such as authenticated /api/v1/healthz; nil uses local time.
	ClusterClock func() time.Time
	// WatchLeaderStream, on a control-plane cluster member, returns a channel
	// that closes when this member loses leadership or its business generation
	// ends, plus whether this member is currently serving as leader. When
	// leading is false, /api/v1/events refuses before opening with 503
	// CLUSTER_LEADER_CHANGING. Nil on a single server.
	WatchLeaderStream func() (lost <-chan struct{}, leading bool)
}

// PeerSyncHooks groups explicitly sourced model/image operations
// so the API dependency surface remains stable as the peer protocol grows.
type PeerSyncHooks struct {
	RetryImage        func(ctx context.Context, imageID uint, nodeUUID string) (*store.ImageNode, error)
	SyncImageWithRate func(ctx context.Context, imageID uint, nodeUUID, sourceNodeUUID string, rateLimitKiB int64) (*store.ImageNode, error)
	ProbeImage        func(ctx context.Context, imageID uint, targetNodeUUID, sourceNodeUUID string) error
	ProbeImageResult  func(ctx context.Context, imageID uint, targetNodeUUID, sourceNodeUUID string) (proto.ImageSyncCopyResult, error)
}

// ModelTransfers start, probe and cancel a model's peer transfer to a node,
// copy its files between two locations (a storage, and a node for a local
// storage) and retry a failed cache copy: controller.ModelTransfers.
type ModelTransfers interface {
	// Sync starts or retries the peer transfer; an empty source lets the
	// controller choose, and a rate of -1 keeps the one recorded.
	Sync(ctx context.Context, modelID uint, nodeUUID, sourceNodeUUID string, rateLimitKiB int) (*store.ModelFile, error)
	Probe(ctx context.Context, modelID uint, targetNodeUUID, sourceNodeUUID string) error
	Cancel(ctx context.Context, modelID uint, nodeUUID string) (*store.ModelFile, error)
	Copy(ctx context.Context, modelID uint, src, dst store.FileRef, rateLimitKiB int) (*store.ModelFile, error)
	// RetryCacheCopy restarts a failed cache copy (controller.RetryCacheCopy).
	RetryCacheCopy(ctx context.Context, ref store.FileRef) error
}

// NodeRuntimeHooks is the hub's view of a node's container runtime: the
// proxy its daemon uses as the agent last reported it, a restart so a
// changed proxy takes effect, and how strictly a Kubernetes node keeps its
// NVIDIA instance pods to their own card (nil when strict, not reported, or
// the node is offline; read from the live session, never stored).
type NodeRuntimeHooks interface {
	NVIDIAIsolation(uuid string) *proto.NVIDIAIsolation
	// UCXNetlinkHang is whether a node's kernel hangs UCX (NIXL): nil when it
	// does not, was not reported, or the node is offline; live, never stored.
	UCXNetlinkHang(uuid string) *proto.UCXNetlinkHang
	RuntimeProxy(uuid string) *proto.RuntimeProxyStatus
	RestartRuntime(ctx context.Context, uuid string) (*proto.RuntimeProxyStatus, error)
	// DialedServerURL is the server address the node's agent reported dialing
	// for its live connection, "" when unknown; live, never stored.
	DialedServerURL(uuid string) string
	// ResourceLimitsUnavailable is why the node's agent cannot enforce
	// container limits (a proto.ErrorResourceLimits* code), "" when it can,
	// predates saying so, or the node is offline; live, never stored.
	ResourceLimitsUnavailable(uuid string) string
}
type apiHandlers struct {
	// catalogWrite is the one lock every template library of this server
	// takes (templateLibrary, inferencecatalog.Library): a catalog write
	// publishes files, commits their references, then prunes, and another
	// writer must not collect files between publication and commit.
	catalogWrite sync.Mutex

	onlineCatalogs sync.Map // known template channel -> *onlineCatalogCache

	sessionPolicy        auth.SessionPolicy
	loginThrottle        loginThrottle
	d                    Deps
	ordersOnce           sync.Once
	gpuCacheMu           sync.Mutex
	gpuCacheAt           time.Time
	gpuCache             *gpuInventoryCache
	gpuCacheGeneration   uint64
	networkSearch        networkSearchCache
	overview             overviewCache // the scheduling overview (scheduling_overview.go)
	serverUpgradeMu      sync.Mutex
	verifiedRunningBuild atomic.Pointer[dto.ServerBuildInfo]
	progressMu           sync.Mutex
	upgradeProgress      dto.ServerUpgradeProgress
	updates              distribution.CheckCache
	templateUpdate       templateUpdateCheck
	// mux is the router the handlers are mounted on, for the assistant's
	// in-process reads (ai_reader.go).
	mux *chi.Mux
	routesState
	// otherTenantSeen latches that a tenant besides the default exists
	// (tenancyInUse): tenants are never deleted, so once read it is never
	// read again.
	otherTenantSeen atomic.Bool
	// extensionNav are the extensions' console menu entries, checked once
	// by Router (extension.go).
	extensionNav []dto.NavContribution
	// extensionRules are what each compiled extension action's routes ask
	// of a credential, for a platform token's reach (token_reach.go);
	// built by Router, read-only afterwards.
	extensionRules *extensionRules
	// publicRoutes are the extensions' AccessPublic routes by "METHOD
	// /api/v1<pattern>", and publicLimits their rate per client address
	// (extension_public.go), read at clock (time.Now; a fixed clock in
	// tests, so a burst refills nothing while it is spent). The second
	// factors' codes are judged at clock too (auth_mfa.go).
	publicRoutes map[string]RouteSpec
	publicLimits *publicLimiter
	clock        func() time.Time
	// aiAsks and mcpCalls count each user's questions and MCP tool calls
	// in flight (ai.go, mcp.go).
	aiAsks, mcpCalls inFlightLimiter
	// slurm is what the server keeps of each Slurm entry in memory: its list
	// digests, its one-time setup codes and what was seen of its setup
	// (slurmcluster.Memory, one Forget for a deleted entry).
	slurm *slurmcluster.Memory
	// kubeConflicts tracks recent Kubernetes node startup and enrollment
	// conflicts in memory with a TTL (kube_conflicts.go).
	kubeConflicts *kubeConflictTracker
	// platformTokenCheckLog rate-limits the log of platform tokens the
	// store could not check (platform_token_check.go).
	platformTokenCheckLog platformTokenCheckLog
}

// orders is the server's order lock and placement hints: Deps.Orders, or for
// a handler built without them one of its own that all its requests share.
func (a *apiHandlers) orders() *lifecycle.Orders {
	a.ordersOnce.Do(func() {
		if a.d.Orders == nil {
			a.d.Orders = &lifecycle.Orders{}
		}
	})
	return a.d.Orders
}
