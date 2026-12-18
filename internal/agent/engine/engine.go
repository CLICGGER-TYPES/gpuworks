// Package engine owns the lifecycle of inference instances on a node: it turns
// InstanceDesiredState objects into running containers via the runtime driver, probes
// health, reports status back to the server, and reconciles orphans. It is the
// agent-side consumer of the desired-state protocol.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/imagepull"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/assets"
	"gpuworks.ai/gpuworks/internal/proto"
)

// Reporter sends an instance status back to the server (via the ctrl stream).
type Reporter func(proto.InstanceStatus)

// Engine reconciles desired instances against running containers.
type Engine struct {
	driver           runtime.Driver
	hostRuntimeFacts func() accelerator.HostRuntime
	prober           gpu.Prober
	report           Reporter
	log              *slog.Logger
	stateDir         string // for extracted assets (libvgpu), the dGPU usage cache
	// hostRoot is the host's root as the agent sees it (kube.HostRoot,
	// "/proc/1/root"), set only for the kube driver, where the agent's own
	// /dev/shm is its pod's private tmpfs rather than the host's. "" for
	// every other driver, where the agent's own /dev/shm already is the
	// host's (see createHostShmLedger, partition_amd.go, partition_ppu.go).
	// A literal, not an import of the kube driver package: the engine stays
	// driver-agnostic, the same reason device_injection.go compares
	// driver.Name() against string literals rather than importing it.
	hostRoot       string
	runtimeMounts  *RuntimeMountManager
	extractLibvgpu func(string) (string, error)
	// checkPorts runs before a container is created (checkEnginePorts).
	checkPorts func(proto.InstanceDesiredState) error
	// owner is labelled on every launched container (workload_labels.go).
	owner workloadOwnerSlot
	// startStall configures the watch for a start that makes no progress
	// (start_stall.go); the zero value uses its constants.
	startStall startStall
	// resourceLimits is whether the current runtime can enforce a launch's
	// container limits (resource_limits.go).
	resourceLimits resourceLimitsVerdict

	mu          sync.Mutex
	assetMu     sync.Mutex // serializes content-addressed cache publication
	partitionMu sync.Mutex // serializes per-card virtual-id allocation
	desired     map[string]proto.InstanceDesiredState
	// desiredKnown is false until the control plane has sent the full
	// desired set once. Before that an empty `desired` means "not told
	// yet", not "this node runs nothing" — the two look identical and
	// reading the second is how a card the platform itself is using gets
	// called somebody else's (see NodeRuntime.cardsInUse).
	desiredKnown    bool
	inFlight        map[string]bool                       // uuid currently being reconciled
	inFlightCancel  map[string]context.CancelFunc         // cancels startup work before removal waits for it
	cleanupRequired map[string]proto.InstanceDesiredState // old generation must be reclaimed before a replacement starts
	pending         map[string]pendingEnsure
	// processes is, by instance UUID, what the agent learned about the
	// instance's engine process (processFacts); it goes with the container.
	processes map[string]*processFacts
	// runtimeEpoch identifies the one serialized start/adopt attempt allowed to
	// publish a runtime observation for an instance. Removal invalidates it
	// before teardown, so a slow inspect cannot publish after replacement.
	runtimeEpoch     map[string]uint64
	nextRuntimeEpoch uint64
	// servingEpoch names, per instance, the start/adopt attempt that reported
	// it running; only such an instance is watched for its container exiting.
	// liveness.go explains why the other maps cannot tell this.
	servingEpoch map[string]uint64
	// Read-only HTTP probes do not occupy inFlight: container exits must still
	// be observed while an engine is slow to answer. One task per instance.
	healthProbes map[string]*healthProbeTask
	// Runtime observations are tied to the ctrl connection that was current
	// before runtime inspection began. The reporter validates that connection
	// epoch again without holding Engine.mu before doing any network I/O.
	captureObservationConnection func() uint64
	reportRuntimeObservation     func(uint64, proto.InstanceStatus) bool

	// residueSettle is the wait between a sleep order and the card memory
	// reading taken as the instance's residue; 0 reads at once.
	residueSettle time.Duration

	headlessProbeInterval time.Duration
	headlessStableChecks  int
	livenessInterval      time.Duration
	healthFailureWindow   time.Duration
	healthProbeInterval   time.Duration
	healthProbeTimeout    time.Duration
	networkInterfaceName  func(string) (string, error)

	// networkConfig reads the node's effective network configuration. The node
	// owns the value (the server can replace it on any state sync); the engine
	// only consumes it, so the two cannot drift apart.
	networkConfig func() proto.NetworkConfig

	// logDrain ships a container's remaining output before removal deletes it.
	logDrain LogDrain

	// puller pulls images from an instance's candidate sources; the node's
	// image.pull RPC shares it (see WithImagePuller).
	puller *imagepull.Puller
	// otherRuntimes lists the node's runtimes besides the active one, to copy
	// a missing image from (WithOtherRuntimes).
	otherRuntimes func(ctx context.Context, active string) []runtime.LocalImageSource
	// cardGate is what a start waits on before launching (SetCardGate).
	cardGate func(ctx context.Context, idents []string, limit time.Duration) bool
	// cardLeaser borrows cards from the node's own allocator (Slurm) before
	// a start; nil on nodes whose cards are the platform's (card_lease.go).
	cardLeaser CardLeaser
	canRebind  func() bool
	// enterStorage waits out a remount of a storage before a new container
	// binds it (storage_gate.go); nil passes at once.
	enterStorage EnterStorage
}

// WithNetworkConfig injects the node's network configuration reader. Its URL
// rewrite rules cover image pulls from an older server's flat reference list
// (a current server plans the candidates itself) as well as model downloads.
func WithNetworkConfig(read func() proto.NetworkConfig) EngineOption {
	return func(engine *Engine) {
		engine.networkConfig = read
	}
}

// WithLibvgpuExtractor replaces where the NVIDIA dGPU library comes from
// (the agent's embedded copy by default): a simulated node writes a stand-in
// its runtime mounts but never loads.
func WithLibvgpuExtractor(extract func(path string) (string, error)) EngineOption {
	return func(engine *Engine) {
		engine.extractLibvgpu = extract
	}
}

func (e *Engine) network() proto.NetworkConfig {
	if e.networkConfig == nil {
		return proto.NetworkConfig{}
	}
	return e.networkConfig()
}

// New builds an Engine. stateDir holds extracted assets (libvgpu) + HAMi cache.
func New(driver runtime.Driver, report Reporter, log *slog.Logger, stateDir string) *Engine {
	return NewWithProber(driver, report, log, stateDir, nil)
}

// NewWithProber builds an Engine with the GPU prober that owns local device
// injection semantics. A nil prober selects the default host prober.
func NewWithProber(driver runtime.Driver, report Reporter, log *slog.Logger, stateDir string, prober gpu.Prober, options ...EngineOption) *Engine {
	if prober == nil {
		prober = gpu.New()
	}
	if log == nil {
		log = slog.Default()
	}
	result := &Engine{
		driver:                driver,
		prober:                prober,
		report:                report,
		log:                   log,
		stateDir:              stateDir,
		hostRoot:              hostRootFor(driver),
		runtimeMounts:         newRuntimeMountManager(stateDir, driver),
		extractLibvgpu:        assets.ExtractLibvgpu,
		checkPorts:            portCheckFor(driver),
		desired:               map[string]proto.InstanceDesiredState{},
		inFlight:              map[string]bool{},
		inFlightCancel:        map[string]context.CancelFunc{},
		cleanupRequired:       map[string]proto.InstanceDesiredState{},
		pending:               map[string]pendingEnsure{},
		processes:             map[string]*processFacts{},
		runtimeEpoch:          map[string]uint64{},
		servingEpoch:          map[string]uint64{},
		healthProbes:          map[string]*healthProbeTask{},
		residueSettle:         defaultResidueSettle,
		headlessProbeInterval: time.Second,
		headlessStableChecks:  3,
		livenessInterval:      defaultLivenessInterval,
		healthFailureWindow:   runningHealthFailureWindow,
		healthProbeInterval:   runningHealthRetryInterval,
		healthProbeTimeout:    engineHealthTimeout,
		networkInterfaceName:  networkInterfaceNameForIP,
	}
	for _, option := range options {
		if option != nil {
			option(result)
		}
	}
	if result.puller == nil {
		result.puller = imagepull.New(imagepull.Config{Log: log, Network: result.network})
	}
	return result
}

// teardown stops and removes an instance's container.
//
// A failed Remove leaves the container rootfs behind and, on udocker, leaves the
// proot process tree holding the GPU while the control plane has already
// forgotten the deployment, so it must reach the control plane rather than only
// the agent log: the instance is reported as removing with the driver's coded
// reason instead of stopped, and the deployment delete path can retry the
// removal it is waiting on.
func (e *Engine) teardown(ctx context.Context, uuid string) bool {
	ended := e.endedContainerID(uuid)
	if err := e.reclaimInstance(ctx, uuid); err != nil {
		e.log.Error("instance teardown pending; resources may still be held", "uuid", uuid, "err", err)
		e.reportCleanupPending(uuid, proto.RuntimeFailure{
			Code:     runtime.TeardownFailureCode(err),
			Resource: containerName(uuid),
			Detail:   err.Error(),
		}, "teardown pending: "+err.Error(), nil)
		return false
	}
	e.report(proto.InstanceStatus{UUID: uuid, State: proto.InstStopped, ContainerID: ended})
	e.log.Info("instance torn down", "uuid", uuid)
	return true
}

// reclaimInstance leaves partition state intact until the container has been
// confirmed absent. Both teardown and failed startup use this ordering.
func (e *Engine) reclaimInstance(ctx context.Context, uuid string) error {
	if err := e.removeContainer(ctx, uuid); err != nil {
		return err
	}
	// The engine process went with its container: a container started
	// later under this UUID is another process.
	e.forgetProcess(uuid)
	if err := e.cleanupPartitionState(uuid); err != nil {
		return fmt.Errorf("remove partition state: %w", err)
	}
	if err := os.RemoveAll(e.preStartDir(uuid)); err != nil {
		return fmt.Errorf("remove pre-start state: %w", err)
	}
	if err := os.RemoveAll(e.peersDir(uuid)); err != nil {
		return fmt.Errorf("remove peers file: %w", err)
	}
	return nil
}

// failAfterContainer reclaims a container that failed to start and reports
// the failure, or reports it removing while the reclaim is pending.
func (e *Engine) failAfterContainer(ctx context.Context, spec proto.InstanceDesiredState, failure proto.RuntimeFailure, message string, measured ...json.RawMessage) {
	var observation json.RawMessage
	if len(measured) > 0 {
		observation = measured[0]
	}
	ended := e.endedContainerID(spec.UUID)
	if err := e.reclaimInstance(ctx, spec.UUID); err != nil {
		e.log.Error("failed instance cleanup pending", "uuid", spec.UUID, "err", err)
		e.reportCleanupPending(spec.UUID, failure, message+"; cleanup pending: "+err.Error(), observation)
		return
	}
	e.reportFailed(spec.UUID, failure, message, failedStatus{ContainerID: ended, Measured: observation})
}

// removeContainer stops and deletes the instance's container, reporting the
// removal error (nil when there was nothing to remove).
func (e *Engine) removeContainer(ctx context.Context, uuid string) error {
	name := containerName(uuid)
	d := e.Driver()
	st, err := d.Status(ctx, name)
	if err != nil {
		return fmt.Errorf("inspect container %s: %w", name, err)
	}
	if !st.Exists {
		return nil
	}
	e.log.Info("stopping instance container", "uuid", uuid, "container", name)
	stopCtx, cancelStop := gracefulStopContext(ctx)
	err = d.Stop(stopCtx, name)
	cancelStop()
	if err != nil {
		// Remove is forced, so a stop that merely timed out is still reclaimed
		// below; the failure only loses the graceful shutdown window.
		e.log.Warn("instance container stop failed; continuing with forced removal", "uuid", uuid, "container", name, "err", err)
	}
	// Removal deletes the container's output with it. Draining after Stop
	// also catches the engine's own shutdown lines.
	release := e.drainLogs(ctx, uuid, !st.Running)
	defer release()
	if err := d.Remove(ctx, name); err != nil {
		return fmt.Errorf("remove container %s: %w", name, err)
	}
	return nil
}

// removeReserve is the part of a removal deadline the graceful stop may not
// spend: a stop that hangs (a wedged daemon, a process stuck in the kernel)
// must still leave the forced removal time to run.
const removeReserve = 10 * time.Second

// gracefulStopContext bounds the stop of a removal so that removeReserve of
// the caller's deadline is left for the forced removal. With no time to spare
// the stop is skipped: the removal is forced anyway.
func gracefulStopContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return ctx, func() {}
	}
	return context.WithDeadline(ctx, deadline.Add(-removeReserve))
}

const (
	maxPreStartScriptBytes = 64 << 10
	preStartMountPath      = proto.PlatformFileDir + "/pre-start.sh"
)

func (e *Engine) preStartDir(uuid string) string {
	manager := e.runtimeMountManager()
	return filepath.Join(manager.purposeRoot("pre-start"), sanitizeID(uuid))
}

func (e *Engine) runtimeMountManager() *RuntimeMountManager {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.runtimeMounts == nil {
		e.runtimeMounts = newRuntimeMountManager(e.stateDir, e.driver)
	}
	return e.runtimeMounts
}

// applyPreStart installs a per-instance wrapper inside the container. The
// wrapper is written on the host and mounted read-only at preStartMountPath,
// and becomes the entrypoint: it runs inside the container on every container
// start, under /bin/sh with set -eu and the container's environment, and then
// execs the engine command with the original argument boundaries intact. A
// failing preparation step exits the container before the engine starts.
func (e *Engine) applyPreStart(ws *runtime.WorkloadSpec, spec proto.InstanceDesiredState) error {
	hasArgv := len(spec.PreStartArgv) > 0
	hasScript := spec.PreStartScript != ""
	if !hasArgv && !hasScript {
		return nil
	}
	if hasArgv && hasScript {
		return fmt.Errorf("pre_start_argv and pre_start_script are mutually exclusive")
	}
	if len(spec.PreStartScript) > maxPreStartScriptBytes {
		return fmt.Errorf("pre_start_script exceeds 64 KiB")
	}
	if len(ws.Entrypoint) == 0 {
		return fmt.Errorf("pre-start requires an explicit engine entrypoint")
	}
	for index, arg := range spec.PreStartArgv {
		if strings.TrimSpace(arg) == "" {
			return fmt.Errorf("pre_start_argv[%d] is empty", index)
		}
	}

	dir, err := e.runtimeMountManager().PrepareInstanceDir("pre-start", sanitizeID(spec.UUID))
	if err != nil {
		return fmt.Errorf("create wrapper directory: %w", err)
	}
	var script strings.Builder
	script.WriteString("#!/bin/sh\nset -eu\n")
	if hasArgv {
		for index, arg := range spec.PreStartArgv {
			if index > 0 {
				script.WriteByte(' ')
			}
			script.WriteString(shellSingleQuote(arg))
		}
		script.WriteByte('\n')
	} else {
		script.WriteString(spec.PreStartScript)
		if !strings.HasSuffix(spec.PreStartScript, "\n") {
			script.WriteByte('\n')
		}
	}
	script.WriteString("exec \"$@\"\n")
	owner, err := e.runtimeMountManager().mountOwner()
	if err != nil {
		return fmt.Errorf("resolve wrapper owner: %w", err)
	}
	hostPath, err := e.runtimeMountManager().writeReadOnlyFileAtomic(dir, "pre-start.sh", []byte(script.String()), owner)
	if err != nil {
		return fmt.Errorf("write wrapper: %w", err)
	}
	e.log.Info("installed pre-start wrapper", "uuid", spec.UUID, "path", hostPath)

	engineCommand := append([]string(nil), ws.Entrypoint...)
	engineCommand = append(engineCommand, ws.Cmd...)
	ws.Entrypoint = []string{"/bin/sh", preStartMountPath}
	ws.Cmd = engineCommand
	ws.Mounts = append(ws.Mounts, runtime.Mount{Source: hostPath, Target: preStartMountPath, ReadOnly: true})
	return nil
}

func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func (e *Engine) reportState(spec proto.InstanceDesiredState, state, id, addr, msg string) {
	e.report(proto.InstanceStatus{
		UUID: spec.UUID, State: state, ContainerID: id, Message: msg, DirectAddr: addr,
	})
}

func (e *Engine) reportStateProgress(spec proto.InstanceDesiredState, state, id, addr, msg, phase string, progress float64, done, total, rate int64) {
	e.report(proto.InstanceStatus{
		UUID: spec.UUID, State: state, ContainerID: id, Message: msg, DirectAddr: addr,
		Phase: phase, Progress: progress, BytesDone: done, BytesTotal: total, RateBPS: rate,
	})
}

// toWorkloadSpec converts a desired InstanceDesiredState into a driver WorkloadSpec.
func toWorkloadSpec(spec proto.InstanceDesiredState, name string) runtime.WorkloadSpec {
	env := map[string]string{}
	for k, v := range spec.Env {
		env[k] = v
	}
	accelerator.DropEmptyPlatformOwnedEnv(env)
	ws := runtime.WorkloadSpec{
		Name:        name,
		Image:       spec.Image,
		Entrypoint:  spec.Entrypoint,
		Cmd:         spec.Argv,
		Env:         env,
		GPUIndexes:  spec.GPUIndexes,
		HostNetwork: spec.HostNetwork,
		ShmBytes:    spec.ShmBytes,
		Ports:       spec.Ports,
		DockerArgs:  spec.DockerArgs,
		Resources:   workloadResources(spec.Resources),
	}
	for _, m := range spec.Mounts {
		ws.Mounts = append(ws.Mounts, runtime.Mount{Source: m.Source, Volume: m.Volume, Target: m.Target, ReadOnly: m.ReadOnly})
	}
	if spec.ModelPath != "" && spec.ModelMount != "" {
		ws.Mounts = append(ws.Mounts, runtime.Mount{
			Source: spec.ModelPath, Target: spec.ModelMount, ReadOnly: true,
		})
	}
	return ws
}

// CleanupOrphans removes gpuworks-managed containers not in the desired set,
// then the KV disk tier directories of deployments with no desired instance.
// Called on connect after SetDesiredFull to reconcile leftovers.
//
// This is the only reclamation path for containers whose deployment is already
// gone from the control plane, so nothing here may fail silently: a listing that
// errors out (which is what an udocker node used to produce, when the sweep was
// hardcoded to `docker ps`) reclaims nothing while looking like a clean node.
// The error is therefore returned to the caller instead of being dropped, along
// with the per-container failures that leave a rootfs behind.
func (e *Engine) CleanupOrphans(ctx context.Context, listContainers func(ctx context.Context) ([]string, error)) error {
	if listContainers == nil {
		return errors.New("orphan cleanup requires a container lister")
	}
	names, err := listContainers(ctx)
	if err != nil {
		return fmt.Errorf("list containers for orphan cleanup: %w", err)
	}
	e.mu.Lock()
	keep := map[string]bool{}
	for uuid := range e.desired {
		keep[containerName(uuid)] = true
	}
	e.mu.Unlock()
	var failures []string
	d := e.Driver()
	for _, n := range names {
		if !strings.HasPrefix(n, "gpuworks-") || keep[n] {
			continue
		}
		e.log.Info("removing orphan container", "name", n)
		if err := d.Stop(ctx, n); err != nil {
			e.log.Warn("orphan container stop failed", "name", n, "err", err)
			failures = append(failures, fmt.Sprintf("%s: stop: %v", n, err))
			continue
		}
		if err := d.Remove(ctx, n); err != nil {
			e.log.Warn("orphan container removal failed; rootfs may remain", "name", n, "err", err)
			failures = append(failures, fmt.Sprintf("%s: remove: %v", n, err))
		}
	}
	if len(failures) > 0 {
		// A container that survived may still have its disk tier mounted: the
		// directories wait for a sweep that removed every orphan.
		return fmt.Errorf("orphan container cleanup failed for %d container(s): %s", len(failures), strings.Join(failures, "; "))
	}
	return e.reclaimOrphanKVDiskDirs()
}

// Driver exposes the runtime driver (for logtail).
func (e *Engine) Driver() runtime.Driver {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.driver
}

// hostRootFor is "/proc/1/root" (kube.HostRoot) for the kube driver, else
// "". See Engine.hostRoot.
func hostRootFor(driver runtime.Driver) string {
	if driver != nil && driver.Name() == "kube" {
		return "/proc/1/root"
	}
	return ""
}

// RunningSpecs returns desired-running, awake instance specs for log shipping.
// Headless workers are included because their startup logs are essential for
// diagnosing distributed failures.
func (e *Engine) RunningSpecs() []proto.InstanceDesiredState {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []proto.InstanceDesiredState
	for _, s := range e.desired {
		if s.DesiredState == "running" && e.processOfLocked(s.UUID).sleepLevel == 0 {
			out = append(out, s)
		}
	}
	return out
}

// StorageUsers returns every instance this agent holds that may have a
// container (running, sleeping, starting, stopping or stopped until its
// container is confirmed gone, an old generation still to be reclaimed), for
// the question "does anything of the
// platform have this directory mounted". settled is false when that cannot
// be answered: the control plane has not sent the instances yet, or one is
// being torn down whose mounts the agent no longer has on record.
func (e *Engine) StorageUsers() (specs []proto.InstanceDesiredState, settled bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	settled = e.desiredKnown
	for _, s := range e.desired {
		// One wanted stopped has no container once its teardown is confirmed;
		// until then it is listed below with what it had mounted.
		if s.DesiredState != "stopped" {
			specs = append(specs, s)
		}
	}
	for _, s := range e.cleanupRequired {
		specs = append(specs, s)
		if s.ModelPath == "" && len(s.Mounts) == 0 {
			settled = false // removed before this agent knew what it mounted
		}
	}
	for uuid := range e.inFlight {
		_, wanted := e.desired[uuid]
		_, reclaiming := e.cleanupRequired[uuid]
		if !wanted && !reclaiming {
			settled = false
		}
	}
	return specs, settled
}

// DesiredKnown reports whether the control plane has told this agent what
// it should be running. Until it has, this agent knows nothing about its
// own instances, which is not the same as having none.
func (e *Engine) DesiredKnown() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.desiredKnown
}

// MetricSpecs returns only instances that expose an HTTP metrics endpoint.
// Distributed headless workers deliberately have no API port.
func (e *Engine) MetricSpecs() []proto.InstanceDesiredState {
	all := e.RunningSpecs()
	out := make([]proto.InstanceDesiredState, 0, len(all))
	for _, spec := range all {
		if !spec.Headless && spec.APIPort > 0 {
			out = append(out, spec)
		}
	}
	return out
}

// ContainerNameFor returns the container name for an instance uuid (logtail).
func (e *Engine) ContainerNameFor(uuid string) string { return containerName(uuid) }
