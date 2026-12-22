package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/agent/collector"
	"gpuworks.ai/gpuworks/internal/agent/engine"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/hostsim"
	"gpuworks.ai/gpuworks/internal/agent/perftest"
	partitionprobe "gpuworks.ai/gpuworks/internal/agent/probe"
	"gpuworks.ai/gpuworks/internal/agent/registryprobe"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/agent/runtime/kube"
	"gpuworks.ai/gpuworks/internal/agent/storagemount"
	"gpuworks.ai/gpuworks/internal/assets"
	"gpuworks.ai/gpuworks/internal/proto"
)

// NodeRuntime is the persistent agent-side controller: it owns the container
// engine and model downloads, and implements conn.Handlers. One instance lives
// for the whole agent process; Bind/Unbind track the current connection so
// status reports route to the live link (and are dropped when offline — the
// server re-syncs and the agent re-reports on the next connect).
type NodeRuntime struct {
	// platform is the node's host allocator relationship (Kubernetes/Slurm).
	// Only platformWork names it.
	platform nodePlatform
	log      *slog.Logger
	// runtimeCtl owns container runtime choice, GPU readiness and daemon proxy.
	// Only runtimeWork names it.
	runtimeCtl nodeRuntimeControl
	engine     *engine.Engine
	bench      *benchEngine
	prober     gpu.Prober
	// cards owns accelerator health, occupancy, dGPU probing and vendor choice.
	// Only cardWork names it.
	cards nodeCards
	// doctor owns the doctor RPC and its single-flight guard. Only doctorWork
	// names it.
	doctor nodeDoctor
	// shared holds the process-wide configuration that multiple owners read
	// (ADR 0066 decision 5).
	shared nodeShared
	// images is the node's image work (images.go). Only imageWork names it.
	images nodeImages
	// networkOps is the node's network probes, benchmarks and UCX monitor
	// (network.go). Only networkWork names it.
	networkOps nodeNetwork
	// link holds the bound control connection, epoch, pending benchmark status
	// queue, and outbound progress gate.
	link nodeLink

	// models owns model file downloads, copies, peer syncs, and eviction.
	// Only modelWork names it.
	models nodeModels

	// serverURL is the control plane's address; the Docker daemon's proxy must
	// never be applied to it.
	serverURL string

	// collectorRunner is nil in production. Tests replace it with a one-shot
	// runner so StartBackground can be verified without waiting ten seconds.
	collectorRunner func(context.Context, *collector.Collector)

	// logs owns instance/node/agent log shipping, the log outbox, logtail,
	// diagnostics archives, and debug sessions. Only logWork names it.
	logs nodeLogs

	// kubeNode is set when the agent runs as a Kubernetes node (--driver=kube):
	// its instances are pods, so the runtime is fixed (refuseRuntimeSwitch).
	kubeNode bool

	// logDir is where agent.log is written (the configured state directory,
	// which a separate models directory does not move).
	logDir string

	nodeToken      atomic.Value // string
	servingForward *servingForwarder

	// host is the machine a simulated node stands for (hostsim); nil on a
	// real node.
	host *hostsim.Host

	// stateDir is the agent's own state directory (udocker, runtime assets,
	// caches). It is fixed for the process: the models root can move with a
	// storage change and must not drag the agent's state along.
	stateDir string
	// storage makes the server's storages usable on this node.
	storage *storageRuntime
}

// SetNodeToken records the credential the serving forwarder derives its TLS
// key and instance tokens from. The server may reissue it on registration.
func (n *NodeRuntime) SetNodeToken(token string) {
	n.nodeToken.Store(token)
	if n.servingForward != nil {
		n.servingForward.apply(n.shared.network(n.serverURL).ServingIP)
	}
}

// instanceAPIPort returns the loopback port lookup for a running instance that
// serves HTTP.
func instanceAPIPort(eng func() *engine.Engine) func(string) (int, bool) {
	return func(instanceUUID string) (int, bool) {
		e := eng()
		if e == nil {
			return 0, false
		}
		for _, spec := range e.RunningSpecs() {
			if spec.UUID == instanceUUID && spec.APIPort > 0 {
				return spec.APIPort, true
			}
		}
		return 0, false
	}
}

// NewNodeRuntime builds the node runtime. If driver is nil it auto-detects
// docker; tests inject a mock driver. modelsDir is the absolute root for
// downloaded model weights.
func NewNodeRuntime(log *slog.Logger, driver runtime.Driver, modelsDir string, forceDriver ...string) *NodeRuntime {
	fd := ""
	if len(forceDriver) > 0 {
		fd = forceDriver[0]
	}
	return newNodeRuntime(log, driver, modelsDir, fd, nil, nil)
}

// registries is the registry prober every pull on the node shares (newPuller).
func newNodeRuntime(log *slog.Logger, driver runtime.Driver, modelsDir, forceDriver string, prober gpu.Prober, registries *registryprobe.Prober, engineOptions ...engine.EngineOption) *NodeRuntime {
	if prober == nil {
		prober = gpu.New()
	}
	stateDir := filepath.Dir(modelsDir)
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		log.Warn("agent state directory unavailable", "path", stateDir, "err", err)
	}
	n := &NodeRuntime{
		log:      log,
		shared:   nodeShared{modelsDir: modelsDir},
		stateDir: stateDir,
		prober:   prober,
		link:     nodeLink{progress: newProgressGate()},
	}
	n.networkOps.netBench = newNetBenchManager()
	n.networkOps.perftest = perftest.Host(stateDir)
	var mountRunner storagemount.Runner
	nodeRoot := ""
	if forceDriver == kube.DriverName {
		// The agent's pod mounts NFS on the host, with the host's
		// mount.nfs, where instance pods see it.
		mountRunner, nodeRoot = kube.HostExec, kube.HostRoot
	}
	n.cards.occupancy.load(filepath.Join(stateDir, cardOccupancyFile))
	// The log shipper reports a broken follow over the node's connection.
	n.logs.instanceLogs.report = logFollowReporter(log, func() func(string, any) error { return n.link.sender() })
	engRef := func() *engine.Engine { return n.engine }
	n.storage = newStorageRuntime(log, stateDir, mountBusy(engRef), storageUsers(engRef, n.modelWork), mountRunner, nodeRoot, storageModelEviction{
		roots:       func() []string { return n.modelWork().storageRoots() },
		dropWaiting: func(target string) { n.modelWork().dropWaitingUnder(target) },
		remove: func(ctx context.Context, target string, beforeStop func() (bool, error), remove func() error) error {
			return n.modelWork().removeModelPathWith(ctx, target, beforeStop, remove)
		},
	})
	tokenRef := func() string { token, _ := n.nodeToken.Load().(string); return token }
	n.servingForward = newServingForwarder(log, tokenRef, instanceAPIPort(engRef))
	if accelerator.HasRuntimeAssetBundles(prober.Vendor()) {
		if installed, err := assets.InstallDomesticRuntimeAssets(filepath.Dir(modelsDir), prober.Vendor()); err != nil {
			log.Warn("domestic runtime asset package unavailable", "vendor", prober.Vendor(), "err", err)
		} else if len(installed) > 0 {
			log.Info("domestic runtime assets installed", "vendor", prober.Vendor(), "version", assets.DomesticRuntimeAssetVersion, "bundles", len(installed))
		}
	}
	// An injected driver is a test harness, whose pulls probe no registry; a
	// detected one is a real node's. Decide before detection replaces nil.
	injected := driver != nil
	if driver == nil {
		selection := detectDriverWaiting(log, filepath.Dir(modelsDir), forceDriver, prober, daemonStartWait)
		driver = selection.driver
		n.runtimeCtl.choice.reset(strings.TrimSpace(forceDriver) == "", selection.fallback)
		n.runtimeCtl.choice.setMissing(selection.missing)
	}
	n.kubeNode = forceDriver == kube.DriverName || (driver != nil && driver.Name() == kube.DriverName)
	puller := n.shared.initPuller(log, injected, registries, func() string { return n.serverURL }, n.runtimeWork().daemonProxy)
	if driver != nil {
		// The node's puller comes first so a caller's own option can replace it.
		options := append([]engine.EngineOption{engine.WithImagePuller(puller)}, engineOptions...)
		options = append(options, engine.WithRuntimeObservationReporter(n.link.captureObservationConnection, func(epoch uint64, st proto.InstanceStatus) bool {
			return n.link.reportRuntimeObservation(n.log, epoch, st)
		}))
		options = append(options, engine.WithNetworkConfig(func() proto.NetworkConfig { return n.shared.network(n.serverURL) }))
		options = append(options, engine.WithLogDrain(n.logWork().drainInstanceLogs))
		options = append(options, engine.WithStorageGate(func(ctx context.Context, paths []string) (func(), error) {
			return n.storageWork().enterAll(ctx, paths, remountWait)
		}))
		if !injected {
			// A test harness's runtime is not the host's: the host's docker
			// images are no source for it.
			options = append(options, engine.WithOtherRuntimes(n.runtimeWork().otherRuntimes))
		}
		reportInst := func(st proto.InstanceStatus) {
			n.link.reportInstance(n.log, n.logWork(), n.cardWork().recheckCardsAfterStartFailure, st)
		}
		n.engine = engine.NewWithProber(driver, reportInst, log, filepath.Dir(modelsDir), prober, options...)
		n.cards.partitionProbe = partitionprobe.New(driver, n.engine, prober.Vendor())
	} else if hasPartitionBackendForVendor(prober.Vendor()) {
		// A runner without a driver reports an explicit skipped result, which is
		// distinct from an old agent that did not know probes at all.
		n.cards.partitionProbe = partitionprobe.New(nil, nil, prober.Vendor())
	}
	n.bench = newBenchEngine(n.link.reportBenchmark, log)
	return n
}

// RuntimeDriverName returns the active driver name ("" if none).
func (n *NodeRuntime) RuntimeDriverName() string {
	d := n.runtimeDriver()
	if d == nil {
		return ""
	}
	return d.Name()
}

func (n *NodeRuntime) runtimeDriver() runtime.Driver {
	if n.engine == nil {
		return nil
	}
	return n.engine.Driver()
}

// ModelsRoot returns the absolute root for downloaded models. The server may
// move it through a state sync, so callers must not assume it never changes.
func (n *NodeRuntime) ModelsRoot() string { return n.shared.modelsRoot() }

// ContainerTerminalArgv exposes the runtime-specific PTY command to conn.
// Docker returns a true exec argv; udocker returns a controlled shell argv
// rebuilt from the tracked workload spec (it is a new proot process, not an
// attach to the model process).
func (n *NodeRuntime) ContainerTerminalArgv(ctx context.Context, id string, cmd []string) ([]string, error) {
	d := n.runtimeDriver()
	if d == nil {
		return nil, errors.New("container terminal runtime is unavailable")
	}
	execer, ok := d.(runtime.PTYExecer)
	if !ok {
		return nil, fmt.Errorf("runtime %s does not support container terminals", d.Name())
	}
	return execer.ExecPTY(ctx, id, cmd)
}

// ContainerTerminalSession binds runtime-specific remote teardown when needed.
// Other drivers retain the existing locally owned PTY/process-tree lifecycle.
func (n *NodeRuntime) ContainerTerminalSession(ctx context.Context, id string, cmd []string) ([]string, func(context.Context) error, error) {
	if driver, ok := n.runtimeDriver().(runtime.PTYSessionExecer); ok {
		return driver.ExecPTYSession(ctx, id, cmd)
	}
	argv, err := n.ContainerTerminalArgv(ctx, id, cmd)
	return argv, nil, err
}

// ContainerTerminalCapabilities reports only capabilities backed by a runtime
// PTY implementation. udocker has its own bit because its shell is simulated
// through a fresh proot invocation with explicit workload context.
func (n *NodeRuntime) ContainerTerminalCapabilities() []string {
	d := n.runtimeDriver()
	if d == nil {
		return nil
	}
	if _, ok := d.(runtime.PTYExecer); !ok {
		return nil
	}
	if strings.EqualFold(d.Name(), "udocker") {
		return []string{proto.CapWebtermContainerUdocker}
	}
	return []string{proto.CapWebtermContainer}
}

// PartitionAssets reports observed files only. Server-side policy decides
// whether those facts make a backend ready for a particular GPU.
func (n *NodeRuntime) PartitionAssets(ctx context.Context) []proto.AssetReport {
	return n.cardWork().partitionAssets(ctx)
}

func (n *NodeRuntime) PartitionProbes(ctx context.Context, reports []proto.AssetReport, gpus []proto.GPUInfo) []proto.PartitionProbeResult {
	return n.cardWork().partitionProbes(ctx, reports, gpus)
}

// CachedPartitionProbes reports the last partition probe results while the
// GPU inventory is unreadable (a stalled vendor CLI).
func (n *NodeRuntime) CachedPartitionProbes() []proto.PartitionProbeResult {
	return n.cardWork().cachedPartitionProbes()
}

// StreamLogs writes the instance container's last 200 lines and then follows
// it (logFollow) until ctx ends, a write fails, or the follow ends with a
// reason, returned as a *proto.LogtailEnd for the stream's end frame.
func (n *NodeRuntime) StreamLogs(ctx context.Context, ref string, follow bool, w io.Writer) error {
	return n.logWork().streamLogs(ctx, ref, follow, w)
}

// listContainers lists the active runtime's container names (for orphan
// cleanup). It must go through the driver: the hardcoded `docker ps` it used to
// run made every udocker node fail with "executable file not found", which the
// orphan sweeper discarded, so containers whose deployment was already gone
// were never reclaimed.
func listContainers(driver runtime.Driver) func(context.Context) ([]string, error) {
	return func(ctx context.Context) ([]string, error) {
		if driver == nil {
			return nil, errors.New("no container runtime is configured")
		}
		return driver.ListContainers(ctx)
	}
}

func errUnknownRPC(m string) error { return proto.UnknownRPCMethod(m) }
