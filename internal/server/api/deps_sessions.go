package api

// memberGroup is how a member of Deps stands toward agent sessions (ADR
// 0126 decision 3, docs/adr/0126-agent-network-events-outside-control-plane-only-businesses.md):
//
//   - memberRead reads the state of agent sessions: whether a node is
//     online, its capabilities, the progress the agents report;
//   - memberCall sends to an agent's session or to a node's host, waits on
//     one or opens a stream to one, SSH to the host included (it fails when
//     the host is cut off just as well);
//   - memberNone goes through no session.
//
// A route of class control_plane may reach only memberNone members, one of
// class session_display memberRead ones as well (route_sessions.go);
// scripts/sessionreach checks it with make check-architecture.
type memberGroup string

const (
	memberNone memberGroup = "none"
	memberRead memberGroup = "read"
	memberCall memberGroup = "call"
)

// depsMemberGroups classifies every member of Deps: a function field as a
// whole, an interface or a type with exported methods method by method, a
// struct of this package field by field, anything else as a whole. A key
// "Field.*" classifies every method of a field at once; only the store and
// the log are classified that way (deps_sessions_test.go), and
// scripts/sessionreach checks that their packages do not import the hub.
// A handler that uses a field whole (passes it on, stores it, asserts its
// type) reaches the strongest group among its members, so a field whose
// methods span groups and that is handed out whole counts as memberCall:
// split the field instead (move the method to an interface of its group).
// Comparing a member with nil reaches nothing.
//
// The groups come from the implementations internal/server/app wires in.
// A new field or method fails TestEveryDepsMemberIsClassified until it is
// classified here.
var depsMemberGroups = map[string]memberGroup{
	"AI.Ask":               memberCall,
	"AI.AskStream":         memberCall,
	"AI.Available":         memberNone,
	"AI.InstanceFindings":  memberNone,
	"AI.ModelFit":          memberNone,
	"AI.ToolEnv":           memberCall,
	"AISecretbox.Decrypt":  memberNone,
	"AISecretbox.Encrypt":  memberNone,
	"AgentConnect":         memberCall, // hub.ServeWS: the agent's session itself
	"AgentUpgrades.Errors": memberRead, // agentupgrade.Service's record of each node's last upgrade error
	"AgentUpgrades.Service.BeginServerUpgrade": memberNone, // holds new agent upgrades while the server upgrades
	"AgentUpgrades.Service.ContinuePreview":    memberRead,
	"AgentUpgrades.Service.Create":             memberRead,
	"AgentUpgrades.Service.Fleet":              memberRead, // reads whether each node's session is up (Transport)
	"AgentUpgrades.Service.Get":                memberNone,
	"AgentUpgrades.Service.Items":              memberNone,
	"AgentUpgrades.Service.List":               memberNone,
	"AgentUpgrades.Service.Preview":            memberRead,
	"AgentUpgrades.Service.Release":            memberNone,
	"AgentUpgrades.Service.Stop":               memberNone,
	"AgentUpgrades.Service.UpgradeNode":        memberRead,
	"Analytics.GPUTime":                        memberNone,
	"Analytics.GPUs":                           memberNone,
	"Analytics.KeyUsage":                       memberNone,
	"Analytics.Quality":                        memberNone,
	"Analytics.Retention":                      memberNone,
	"Analytics.RetentionStatus":                memberNone,
	"Analytics.SetRetention":                   memberNone,
	"Analytics.Usage":                          memberNone,
	"AuthSigner.CatalogSaveToken":              memberNone,
	"AuthSigner.ValidCatalogSave":              memberNone,
	"AuthSigner.Sign":                          memberNone,
	"AuthSigner.Verify":                        memberNone,
	"AuthSigner.VerifyAt":                      memberNone,
	"Batches.Cancel":                           memberNone,
	"Batches.CreateFromUpload":                 memberRead, // checks the models through the shared lists and preparation
	"Batches.Dictionary":                       memberRead, // model states through the shared lists and preparation
	"Batches.Download":                         memberNone,
	"Batches.Get":                              memberRead, // model states through the shared lists and preparation
	"Batches.List":                             memberNone, // model states through the shared lists and preparation
	"Benchmarks.ArtifactDir":                   memberNone,
	"Benchmarks.Executions.Cancel":             memberCall, // waits for the run's requests to instances to end
	"Benchmarks.FetchDetail":                   memberNone, // fetches a published detail file from another member
	"Benchmarks.Tokenizers.Path":               memberNone, // a missing file comes from another control-plane member
	"Benchmarks.Tokenizers.PathForRun":         memberNone, // retries across sync intervals from another control-plane member
	"Benchmarks.Tokenizers.Store":              memberNone,
	"Benchmarks.Tokenizers.StoreExisting":      memberNone,
	"Bus.Advance":                              memberNone,
	"Bus.Generation":                           memberNone,
	"Bus.Publish":                              memberNone,
	"Bus.PublishChange":                        memberNone,
	"Bus.PublishTenantChange":                  memberNone,
	"Bus.Subscribe":                            memberNone,
	"CallNode":                                 memberCall,
	"CardHealth.Detail":                        memberCall,
	"CardHealth.LiveEpisodes":                  memberRead, // kept from the agents' status reports
	"CardHealth.Node":                          memberRead, // kept from the agents' status reports
	"CatalogPackages.KeepReceived":             memberNone,
	"CatalogPackages.Load":                     memberNone,
	"CatalogPackages.LoadContext":              memberNone,
	"CatalogPackages.Pack":                     memberNone,
	"CatalogPackages.PackContext":              memberNone,
	"CatalogPackages.Prune":                    memberNone,
	"CatalogPackages.PruneReceived":            memberNone,
	"CatalogPackages.PruneUnreferenced":        memberNone,
	"CatalogPackages.Put":                      memberNone,
	"CatalogPackages.PutArchive":               memberNone,
	"CatalogPackages.PutLoaded":                memberNone,
	"CatalogPackages.PutOfficial":              memberNone,
	"CatalogPackages.PutReceived":              memberNone,
	"CatalogPackages.ReadAsset":                memberNone,
	"CatalogPackages.ReadAssetContext":         memberNone,
	"CatalogPackages.ReadDocumentation":        memberNone,
	"CatalogPackages.ReadDocumentationContext": memberNone,
	"CatalogPackages.ReadReceived":             memberNone,
	"CatalogPackages.Remove":                   memberNone,
	"CatalogPackages.RemoveReceived":           memberNone,
	"CatalogPackages.SetMaterials":             memberNone,
	"CatalogTemplates.Export":                  memberCall, // probes the running instance through the gateway
	"Outside.Marketplace.AnnotateCopies":       memberNone,
	"Outside.Marketplace.ReadOriginal":         memberNone,
	"Outside.Marketplace.VerifyDeployment":     memberNone,
	"Outside.Marketplace.ConfirmOnline":        memberNone,
	"Outside.Marketplace.ConfirmFile":          memberNone,
	"Outside.Marketplace.PreviewOnline":        memberNone,
	"Outside.Marketplace.PreviewFile":          memberNone,
	"Outside.Marketplace.CatalogPage":          memberNone,
	"Outside.Marketplace.ListPlans":            memberNone,
	"Outside.Marketplace.PlanDetail":           memberNone,
	"Outside.Marketplace.ResolveLink":          memberNone,
	"Outside.Marketplace.OnlineEnabled":        memberNone,
	"Diagnostics.DebugStatus":                  memberNone,
	"Diagnostics.ListBundles":                  memberNone, // asks the other control-plane members, no agent
	"Diagnostics.SuggestScope":                 memberNone, // reads local/replicated store only
	"Diagnostics.LocateBundle":                 memberNone, // asks the other control-plane members, no agent
	"Diagnostics.OpenBundle":                   memberNone,
	"Diagnostics.OpenKeptBundle":               memberNone, // streams from another control-plane member
	"Diagnostics.StartBundle":                  memberCall, // collects from nodes after the answer
	"Diagnostics.StartDebug":                   memberCall, // calls each node to raise its log level
	"Diagnostics.StopDebug":                    memberCall, // calls each node to end its debug logs
	"Experience.Reset":                         memberNone,
	"Experience.RotatePassword":                memberNone,
	"Experience.SetEnabled":                    memberNone,
	"Experience.Status":                        memberNone,
	"Extensions.Accounts.BindingKey":           memberNone,
	"Extensions.Accounts.DiscardSignInTicket":  memberNone,
	"Extensions.Accounts.RedeemSignInTicket":   memberNone,
	"Extensions.Accounts.RefusalKey":           memberNone,
	"Extensions.Banners":                       memberNone,
	"Extensions.CountLimits.Check":             memberNone, // the counter's snapshot of what each tenant holds
	"Extensions.CountLimits.DeploymentsCap":    memberNone,
	"Extensions.CountLimits.Limited":           memberNone,
	"Extensions.CountLimits.TenantLimits":      memberNone,
	"Extensions.Dynamic":                       memberNone,
	"Extensions.Edition":                       memberNone,
	"Extensions.Extensions":                    memberNone,
	"Extensions.Features.Access":               memberNone,
	"Extensions.Features.Admit":                memberNone,
	"Extensions.Features.Declared":             memberNone,
	"Extensions.Features.Require":              memberNone,
	"Extensions.Features.States":               memberNone,
	"Extensions.Finish":                        memberNone,
	"Extensions.Platform.PlatformLimit":        memberNone,
	"Extensions.PlatformOwner":                 memberNone,
	"Extensions.Plugins.Catalog":               memberNone,
	"Extensions.Plugins.Check":                 memberNone,
	"Extensions.Plugins.Disable":               memberNone,
	"Extensions.Plugins.Enable":                memberNone,
	"Extensions.Plugins.Impact":                memberNone,
	"Extensions.Plugins.Install":               memberNone,
	"Extensions.Plugins.List":                  memberNone,
	"Extensions.Plugins.Logs":                  memberNone,
	"Extensions.Plugins.Override":              memberNone,
	"Extensions.Plugins.Overrides":             memberNone,
	"Extensions.Plugins.RemoveOverride":        memberNone,
	"Extensions.Plugins.Restart":               memberNone,
	"Extensions.Plugins.Rollback":              memberNone,
	"Extensions.Plugins.State":                 memberNone,
	"Extensions.Plugins.Uninstall":             memberNone,
	"Extensions.Plugins.Upgrade":               memberNone,
	"Extensions.Plugins.WriteMetrics":          memberNone,
	"Extensions.Restrictions":                  memberNone,
	"Extensions.TenantCapacity":                memberNone, // pushed state's snapshot
	"Extensions.RouteActions":                  memberNone,
	"Extensions.SignInOnPage":                  memberNone, // the modules' own snapshot
	"Extensions.SignIns":                       memberNone,
	"FetchModelMeta":                           memberNone,
	"ForgetInitialCredentials":                 memberNone,
	"Gateway.PlaygroundFilter":                 memberRead, // checks agent connectivity for distributed replicas
	"Gateway.WakeHeld":                         memberNone, // requests the gateway holds in its own memory
	"Health.ClusterClock":                      memberNone, // leader-adjusted UTC clock for local credential checks
	"Health.LeaderTermSince":                   memberNone, // when this cluster member's leadership term began
	"Health.MemberAnswers":                     memberNone, // the control-plane cluster member's own answers
	"Health.SessionCount":                      memberRead,
	"Health.WatchLeaderStream":                 memberNone, // closes open /api/v1/events streams on leadership loss
	"ImageExists":                              memberCall,
	"ImageFetch.Cancel":                        memberCall,
	"ImageFetch.Pull":                          memberCall,
	"ImageFetch.Remove":                        memberCall,
	"InspectImage":                             memberCall,
	"InstallSh":                                memberNone,
	"KickNode":                                 memberCall,
	"Lists.Rows":                               memberRead, // assembled with Online and the preparation reads
	"Lists.TenantRows":                         memberRead, // Rows over one tenant: the same read
	"Log.*":                                    memberNone, // the server's log: every method, by type (deps_sessions_test.go)
	"LogsContext":                              memberNone,
	"LogsHistogram":                            memberNone,
	"LogsSearch":                               memberNone,
	"MetricsLatest":                            memberNone,
	"MetricsQuery":                             memberNone,
	"ModelLogos.Dir":                           memberNone,
	"ModelLogos.Fetch":                         memberNone, // fetches a missing logo from another control-plane member
	"ModelLogos.Keep":                          memberNone,
	"ModelTransfers.Cancel":                    memberCall,
	"ModelTransfers.Copy":                      memberCall,
	"ModelTransfers.Probe":                     memberCall,
	"ModelTransfers.RetryCacheCopy":            memberCall,
	"ModelTransfers.Sync":                      memberCall,
	"Monitor.At":                               memberRead, // the same service at another time: as strong as its reads
	"Monitor.Deployment":                       memberRead,
	"Monitor.Distributions":                    memberRead,
	"Monitor.Health":                           memberRead,
	"Monitor.Latency":                          memberRead,
	"Monitor.LookupRequests":                   memberRead,
	"Monitor.Metrics":                          memberRead,
	"Monitor.Overview":                         memberRead,
	"Monitor.Requests":                         memberRead,
	"Monitor.Series":                           memberRead,
	"Monitor.Signals":                          memberRead,
	"Networks.Attach":                          memberNone,
	"Networks.AttachNodes":                     memberNone,
	"Networks.CanServe":                        memberNone,
	"Networks.ComputeGroup":                    memberNone,
	"Networks.CreateNetwork":                   memberNone,
	"Networks.Dedicated":                       memberNone,
	"Networks.DeleteNetwork":                   memberNone,
	"Networks.Detach":                          memberNone,
	"Networks.EditHCAs":                        memberNone,
	"Networks.Endpoints":                       memberNone,
	"Networks.FreshState":                      memberNone,
	"Networks.NodeNetworks":                    memberNone,
	"Networks.PeerRelayAllowedByID":            memberNone,
	"Networks.Resolve":                         memberNone,
	"Networks.ServingEndpoints":                memberNone,
	"Networks.ServingIP":                       memberNone,
	"Networks.SetManagementRolesOff":           memberNone,
	"Networks.State":                           memberNone,
	"Networks.StoragePath":                     memberNone,
	"Networks.UpdateLabel":                     memberNone,
	"Networks.UpdateManagementRoles":           memberNone,
	"Networks.UpdateNetwork":                   memberNone,
	"Networks.UpdateOverrides":                 memberNone,
	"NodeCaps":                                 memberRead,
	"NodeDoctor.Diagnose":                      memberCall,
	"NodeInstaller.InstallSSH":                 memberCall,
	"NodePrecheck.PrecheckSSH":                 memberCall,
	"NodeRuntime.DialedServerURL":              memberRead,
	"NodeRuntime.NVIDIAIsolation":              memberRead,
	"NodeRuntime.ResourceLimitsUnavailable":    memberRead,
	"NodeRuntime.RestartRuntime":               memberCall,
	"NodeRuntime.RuntimeProxy":                 memberRead,
	"NodeRuntime.UCXNetlinkHang":               memberRead,
	"NodeStreams.AwaitDataLane":                memberCall,
	"NodeStreams.DataLaneAttached":             memberRead,
	"NodeStreams.OpenLargeFileRead":            memberCall,
	"NodeStreams.OpenLogtail":                  memberCall,
	"NodeStreams.OpenStorageDownload":          memberCall,
	"NodeStreams.UploadStorageFile":            memberCall,
	"NodeSync.PushKubeSettings":                memberCall,
	"NodeSync.RequestNetworkSync":              memberCall,
	"NodeSync.RequestSync":                     memberCall,
	"NodeSync.ResetServerDialBackoff":          memberCall, // makes the server dial the node now
	"NodeSync.SyncNode":                        memberCall,
	"NodeSync.SyncNodeContext":                 memberCall,
	"Notices.List":                             memberNone,
	"Notices.MarkRead":                         memberNone,
	"Notices.Refresh":                          memberNone,
	"Online":                                   memberRead,
	"OpenTerminal":                             memberCall,
	"Orders.BeginTerm":                         memberNone,
	"Orders.ConsumePlacementHint":              memberNone,
	"Orders.EndTerm":                           memberNone,
	"Orders.ForgetPlacementHint":               memberNone,
	"Orders.ForgetPlacementHints":              memberNone,
	"Orders.ForgetWakeSightings":               memberNone,
	"Orders.HintPlacement":                     memberNone,
	"Orders.Lock":                              memberNone,
	"Orders.LockForTerm":                       memberNone,
	"Orders.NextPlacementHint":                 memberNone,
	"Orders.RequireTerm":                       memberNone,
	"Orders.Sightings":                         memberNone,
	"Outside.AllowPrivateHosts":                memberNone,
	"Outside.Channel.Download":                 memberNone,
	"Outside.Channel.FetchIndex":               memberNone,
	"Outside.Channel.FetchIndexReporting":      memberNone,
	"Outside.Channel.FetchNotices":             memberNone,
	"Outside.Channel.HasChannel":               memberNone,
	"Outside.Channel.ProbeIndex":               memberNone,
	"Outside.Channel.ReadFile":                 memberNone,
	"Outside.Community.Browse":                 memberNone,
	"PeerSync.ProbeImage":                      memberCall,
	"PeerSync.ProbeImageResult":                memberCall,
	"PeerSync.RetryImage":                      memberCall,
	"PeerSync.SyncImageWithRate":               memberCall,
	"PlaygroundV1.ServeHTTP":                   memberCall,
	"Preparation.CachePhase":                   memberRead,
	"Preparation.ModelCopyObservation":         memberRead,
	"Preparation.ModelFetchRetry":              memberRead,
	"Preparation.PreparationGeneration":        memberRead,
	"Preparation.PreparationNodes":             memberRead,
	"Providers.Add":                            memberNone,
	"Providers.AfterInstanceTerminal":          memberNone,
	"Providers.ApplyToCluster":                 memberNone,
	"Providers.AvailableKinds":                 memberNone,
	"Providers.BeforeCreate":                   memberNone,
	"Providers.CachedClusters":                 memberNone,
	"Providers.CachedHPCClusters":              memberNone,
	"Providers.CanListHPCClusters":             memberNone,
	"Providers.CanRunSlurmSetup":               memberNone,
	"Providers.ClusterKubeconfig":              memberNone,
	"Providers.ClusterRollout":                 memberNone,
	"Providers.Clusters":                       memberNone,
	"Providers.ConfigureDrivers":               memberNone,
	"Providers.CreateInstance":                 memberNone,
	"Providers.DeleteInstance":                 memberNone,
	"Providers.DriverCredentials":              memberCall, // hands out the driver, which installs over SSH (ConfigureDrivers)
	"Providers.EditableCredentials":            memberNone,
	"Providers.ForgetAccount":                  memberNone,
	"Providers.HPCClusters":                    memberNone,
	"Providers.HPCSharedModelDir":              memberNone,
	"Providers.ImportLegacyHostKeys":           memberNone,
	"Providers.Install":                        memberCall, // installs the agent over SSH
	"Providers.InstanceDetail":                 memberNone,
	"Providers.KindCapabilities":               memberNone,
	"Providers.ObservedAccountIssues":          memberNone,
	"Providers.OnCreateFailed":                 memberNone,
	"Providers.Power":                          memberNone,
	"Providers.PreDeleteCheck":                 memberNone,
	"Providers.Precheck":                       memberCall, // checks the instance over SSH
	"Providers.Record":                         memberNone,
	"Providers.RemoveFromCluster":              memberNone,
	"Providers.RequiresStopConfirmation":       memberNone,
	"Providers.ResizeInstance":                 memberNone,
	"Providers.RunSlurmSetup":                  memberCall, // runs commands on the cluster's hosts through the cloud's command channel
	"Providers.ServerDialAddress":              memberNone,
	"Providers.SetAgentBinaryReader":           memberNone,
	"Providers.SetConnectionTestRunner":        memberNone,
	"Providers.SetDataDir":                     memberNone,
	"Providers.SetDriver":                      memberNone,
	"Providers.SetSSHPrechecker":               memberNone,
	"Providers.ShownHPCClusters":               memberNone,
	"Providers.SlurmApplyTarget":               memberNone,
	"Providers.SlurmApplyTargets":              memberNone,
	"Providers.SlurmClusterNodeNames":          memberNone,
	"Providers.Sync":                           memberNone,
	"Providers.TestConnection":                 memberNone,
	"Providers.TestSavedConnection":            memberNone,
	"Providers.Update":                         memberNone,
	"Providers.ValidateLegacyHostKeys":         memberNone,
	"Providers.WithStore":                      memberNone,
	"ProxyV1.ServeHTTP":                        memberCall,
	"RecentRejects":                            memberRead, // the hub's record of refused agent handshakes
	"Recovery.Trigger":                         memberCall,
	"SchedulingActivity.Activity":              memberNone,
	"SchedulingActivity.DeploymentsOnNodes":    memberNone,
	"SchedulingActivity.SharingRows":           memberNone, // reads the series through the query it is given: MetricsQuery's group
	"SchedulingActivity.SharingStats":          memberNone,
	"Server.AutoCheckUpdates":                  memberNone,
	"Server.InstallDir":                        memberNone,
	"Server.InstallID":                         memberNone,
	"Server.Listen":                            memberNone,
	"Server.LoopbackURL":                       memberNone,
	"Server.RaiseDataFileTenancy":              memberNone, // this server's own files
	"Server.ReleaseRefusedByData":              memberNone,
	"Server.Restart":                           memberNone,
	"Server.RollbackResult":                    memberNone,
	"Server.SelfUpgradeBlocker":                memberNone,
	"Server.SetAutoCheckUpdates":               memberNone,
	"Server.SetUpdateChannel":                  memberNone,
	"Server.StorageDeniedPaths":                memberNone,
	"Server.UpdateChannel":                     memberNone,
	"Server.UpdateListen":                      memberNone,
	"Server.Upgrade":                           memberNone,
	"ServerDialAgent":                          memberCall,
	"Store.*":                                  memberNone, // the replicated database: every method, by type (deps_sessions_test.go)
	"Telemetry.Export":                         memberNone,
	"Telemetry.TestExport":                     memberNone,
	"Telemetry.UpdateExport":                   memberNone,
	"Terminal.Active":                          memberNone, // store only: admission and audit
	"Terminal.Begin":                           memberNone, // store only: admission and audit
	"UIHandler.ServeHTTP":                      memberNone,
	"UsageReport.Counters":                     memberNone,
	"UsageReport.Preview":                      memberRead, // the report counts online nodes from the session count
	"UsageReport.SetEnabled":                   memberNone,
	"UsageReport.Status":                       memberNone,
}
