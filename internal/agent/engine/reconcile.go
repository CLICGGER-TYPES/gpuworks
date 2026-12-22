package engine

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
)

// containerName is the deterministic docker name for an instance (enables
// adoption after an agent restart and orphan cleanup).
func containerName(uuid string) string {
	short := uuid
	if len(short) > 12 {
		short = short[:12]
	}
	return "gpuworks-" + short
}

// SetDesiredFull replaces the entire desired set (state.sync). Instances no
// longer present are torn down.
func (e *Engine) SetDesiredFull(ctx context.Context, specs []proto.InstanceDesiredState) {
	e.mu.Lock()
	old := make(map[string]proto.InstanceDesiredState, len(e.instances))
	for uuid, r := range e.instances {
		if r.hasDesired {
			old[uuid] = r.desired
			r.hasDesired = false
			r.desired = proto.InstanceDesiredState{}
		}
	}
	e.desiredKnown = true
	for _, s := range specs {
		if s.DesiredState == "stopped" {
			previous, known := old[s.UUID]
			if !known {
				previous = s
			}
			e.requireCleanupLocked(previous)
			e.cancelEnsureLocked(s.UUID)
		}
		e.setDesiredLocked(s)
	}
	// Find removed.
	var removed []proto.InstanceDesiredState
	for uuid, spec := range old {
		if _, ok := e.desiredLocked(uuid); !ok {
			e.requireCleanupLocked(spec)
			r := e.instanceLocked(uuid)
			if !r.inFlight {
				r.inFlight = true // serialize teardown with a same-UUID re-add
				removed = append(removed, spec)
			} else {
				e.cancelEnsureLocked(uuid)
			}
			e.invalidateRuntimeEpochLocked(uuid)
			r.hasPending = false
			r.pending = pendingEnsure{}
		}
	}
	// A previous teardown may have failed after its desired entry was removed.
	// A later full sync retries that cleanup even though the UUID is absent
	// from both the old and new desired maps.
	for _, r := range e.instances {
		if r.hasCleanup && !r.hasDesired && !r.inFlight {
			r.inFlight = true
			removed = append(removed, r.cleanup)
		}
	}
	e.mu.Unlock()

	for _, spec := range removed {
		e.finishEnsure(spec)
	}
	e.reconcileAll(ctx)
}

// ApplyUpdate merges an incremental update (state.update).
func (e *Engine) ApplyUpdate(ctx context.Context, specs []proto.InstanceDesiredState, removed []string) {
	e.mu.Lock()
	for _, s := range specs {
		if s.DesiredState == "stopped" {
			previous, known := e.desiredLocked(s.UUID)
			if !known {
				previous = s
			}
			e.requireCleanupLocked(previous)
			e.cancelEnsureLocked(s.UUID)
		}
		e.setDesiredLocked(s)
	}
	// The specs are kept, not just the uuids: releasing a deployment's managed
	// directories needs to know what the instance was. An uuid this agent never
	// knew is still torn down, in case a container outlived the desired state.
	removedSpecs := make([]proto.InstanceDesiredState, 0, len(removed))
	for _, uuid := range removed {
		spec, known := e.desiredLocked(uuid)
		if !known {
			spec = proto.InstanceDesiredState{UUID: uuid}
		}
		e.requireCleanupLocked(spec)
		r := e.instanceLocked(uuid)
		if !r.inFlight {
			r.inFlight = true // serialize teardown with a same-UUID re-add
			removedSpecs = append(removedSpecs, spec)
		} else {
			e.cancelEnsureLocked(uuid)
		}
		r.hasDesired = false
		r.desired = proto.InstanceDesiredState{}
		e.invalidateRuntimeEpochLocked(uuid)
		r.hasPending = false
		r.pending = pendingEnsure{}
	}
	e.mu.Unlock()

	for _, spec := range removedSpecs {
		e.finishEnsure(spec)
	}
	for _, s := range specs {
		e.ensure(ctx, s)
	}
}

// reconcileAll ensures every desired instance.
func (e *Engine) reconcileAll(ctx context.Context) {
	e.mu.Lock()
	specs := make([]proto.InstanceDesiredState, 0, len(e.instances))
	for _, r := range e.instances {
		if r.hasDesired {
			specs = append(specs, r.desired)
		}
	}
	e.mu.Unlock()
	for _, s := range specs {
		e.ensure(ctx, s)
	}
}

// ensure brings one instance to its desired state (async; guarded per-uuid).
type pendingEnsure struct {
	ctx  context.Context
	spec proto.InstanceDesiredState
}

func (e *Engine) requireCleanupLocked(spec proto.InstanceDesiredState) {
	r := e.instanceLocked(spec.UUID)
	if !r.hasCleanup {
		r.hasCleanup = true
		r.cleanup = spec
	}
}

func (e *Engine) cancelEnsureLocked(uuid string) {
	if r := e.instances[uuid]; r != nil && r.inFlightCancel != nil {
		r.inFlightCancel()
	}
}

func (e *Engine) ensure(ctx context.Context, spec proto.InstanceDesiredState) {
	e.mu.Lock()
	current, desired := e.desiredLocked(spec.UUID)
	if !desired {
		e.mu.Unlock()
		return
	}
	// The desired map is authoritative. A queued call may have waited behind a
	// prior reconcile while a later sync replaced its spec.
	spec = current
	r := e.instanceLocked(spec.UUID)
	if r.inFlight {
		// A state sync on a replacement connection must not disappear behind an
		// inspect started for the old connection. Keep only the newest desired
		// request and run it as soon as the serialized attempt finishes.
		r.hasPending = true
		r.pending = pendingEnsure{ctx: ctx, spec: spec}
		e.mu.Unlock()
		return
	}
	r.inFlight = true
	e.cancelHealthProbeLocked(spec.UUID)
	e.nextRuntimeEpoch++
	epoch := e.nextRuntimeEpoch
	e.runtimeEpoch[spec.UUID] = epoch
	attemptCtx, cancel := context.WithCancel(ctx)
	r.inFlightCancel = cancel
	e.mu.Unlock()
	e.runEnsure(attemptCtx, spec, epoch)
}

func (e *Engine) runEnsure(ctx context.Context, spec proto.InstanceDesiredState, epoch uint64) {
	go func() {
		defer e.finishEnsure(spec)
		e.mu.Lock()
		r := e.instances[spec.UUID]
		desired := r != nil && r.hasDesired
		currentEpoch := e.runtimeEpoch[spec.UUID] == epoch
		cleanupRequired := r != nil && r.hasCleanup
		e.mu.Unlock()
		if !desired || !currentEpoch || ctx.Err() != nil {
			return
		}
		if cleanupRequired {
			return // finishEnsure reclaims the prior generation before any start.
		}
		if spec.DesiredState == "stopped" {
			e.mu.Lock()
			e.requireCleanupLocked(spec)
			e.mu.Unlock()
			return
		}
		e.startOrAdoptEpoch(ctx, spec, epoch)
		e.reconcilePartitionLimit(spec)
		// Headless distributed workers have no HTTP sleep endpoint and must
		// remain awake for the lifetime of their leader. Only reconcile sleep
		// when this attempt reached serving (servingEpoch == epoch) and has not
		// been cancelled, so a failed or interrupted start never emits an ack.
		if !spec.Headless && ctx.Err() == nil && e.isServingEpoch(spec.UUID, epoch) {
			e.reconcileSleep(ctx, spec)
		}
	}()
}

func (e *Engine) isServingEpoch(uuid string, epoch uint64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.servingEpochLocked(uuid) == epoch
}

func (e *Engine) finishEnsure(spec proto.InstanceDesiredState) {
	uuid := spec.UUID
	e.mu.Lock()
	e.cancelEnsureLocked(uuid)
	var cleanupSpec proto.InstanceDesiredState
	var cleanup bool
	if r := e.instances[uuid]; r != nil {
		r.inFlightCancel = nil
		cleanupSpec, cleanup = r.cleanup, r.hasCleanup
	}
	if _, desired := e.desiredLocked(uuid); !desired && !cleanup {
		cleanupSpec, cleanup = spec, true
		e.requireCleanupLocked(spec)
	}
	e.mu.Unlock()

	if cleanup {
		// The old attempt has exited. A removal followed by a same-UUID add
		// still has to reclaim its container and partition before replacement.
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		ended := e.endedContainerID(uuid)
		cleanupErr := e.reclaimInstance(cleanupCtx, uuid)
		cancel()
		if cleanupErr != nil {
			// A later sync/update can retry cleanup. Never hand the queued
			// replacement to a runtime that may still hold the old quota.
			// Release the attempt before reporting: a sync sent in reaction to
			// the report must find the teardown retryable, not still in flight.
			e.mu.Lock()
			if r := e.instances[uuid]; r != nil {
				r.inFlight = false
				r.hasPending = false
				r.pending = pendingEnsure{}
				e.pruneInstanceLocked(uuid)
			}
			e.mu.Unlock()
			e.log.Error("instance teardown pending; resources may still be held", "uuid", uuid, "err", cleanupErr)
			e.reportCleanupPending(uuid, proto.RuntimeFailure{
				Code:     runtime.TeardownFailureCode(cleanupErr),
				Resource: containerName(uuid),
				Detail:   cleanupErr.Error(),
			}, "teardown pending: "+cleanupErr.Error(), nil)
			return
		}
		e.releaseKVDiskDir(cleanupSpec)
		e.mu.Lock()
		if r := e.instances[uuid]; r != nil {
			r.hasCleanup = false
			r.cleanup = proto.InstanceDesiredState{}
		}
		current, desired := e.desiredLocked(uuid)
		if !desired || current.DesiredState == "stopped" {
			e.mu.Unlock()
			e.report(proto.InstanceStatus{UUID: uuid, State: proto.InstStopped, ContainerID: ended})
			e.log.Info("instance torn down", "uuid", uuid)
			e.mu.Lock()
		}
	} else {
		e.mu.Lock()
	}
	var pending pendingEnsure
	var queued bool
	if r := e.instances[uuid]; r != nil {
		pending, queued = r.pending, r.hasPending
		r.hasPending = false
		r.pending = pendingEnsure{}
	}
	current, desired := e.desiredLocked(uuid)
	if !desired || (cleanup && current.DesiredState == "stopped") || (!cleanup && !queued) {
		if r := e.instances[uuid]; r != nil {
			r.inFlight = false
			e.pruneInstanceLocked(uuid)
		}
		e.mu.Unlock()
		return
	}
	// A queued update or a re-add during cleanup starts only after the old
	// generation is absent. Keep the serialized ownership across the handoff.
	if !queued {
		pending.ctx = context.Background()
	}
	e.nextRuntimeEpoch++
	epoch := e.nextRuntimeEpoch
	e.runtimeEpoch[uuid] = epoch
	attemptCtx, cancel := context.WithCancel(pending.ctx)
	e.instanceLocked(uuid).inFlightCancel = cancel
	e.mu.Unlock()
	e.runEnsure(attemptCtx, current, epoch)
}

// startOrAdopt ensures a running, healthy container for the spec.
// startOrAdopt is retained as the synchronous test seam. Reconciliation uses
// startOrAdoptEpoch with the epoch allocated by ensure.
func (e *Engine) startOrAdopt(ctx context.Context, spec proto.InstanceDesiredState) {
	e.mu.Lock()
	e.nextRuntimeEpoch++
	epoch := e.nextRuntimeEpoch
	e.runtimeEpoch[spec.UUID] = epoch
	if _, ok := e.desiredLocked(spec.UUID); !ok {
		e.setDesiredLocked(spec)
	}
	e.mu.Unlock()
	e.startOrAdoptEpoch(ctx, spec, epoch)
}

func (e *Engine) startOrAdoptEpoch(ctx context.Context, spec proto.InstanceDesiredState, epoch uint64) {
	name := containerName(spec.UUID)
	// One driver for the whole start/adopt attempt: a runtime switch mid-attempt
	// must not hand earlier steps and later steps two different runtimes.
	driver := e.Driver()
	// The cards this instance is bound to may carry different device indexes
	// than when it was placed; everything below works in current indexes.
	if err := e.resolveBoundCards(ctx, &spec); err != nil {
		e.failLaunch(spec, err, proto.ErrorAcceleratorCardMissing, proto.PhaseContainerPrepare, err.Error())
		return
	}
	rebound, err := e.leaseCards(ctx, &spec)
	if err != nil {
		if ctx.Err() == nil {
			e.failLaunch(spec, err, proto.ErrorCardLeaseFailed, proto.PhaseContainerPrepare, err.Error())
		}
		return
	}
	ws := e.instanceWorkloadSpec(spec, name)
	if err := applyDistributedNetworkInterface(&ws, spec, e.proberVendor(), e.networkInterfaceName); err != nil {
		e.failLaunch(spec, err, proto.ErrorDistributedNetworkUnavailable, proto.PhaseContainerPrepare, "distributed network interface selection failed: "+err.Error())
		return
	}

	// An inspection error does not prove the container is absent. Keep the
	// claim and retry locally; InstRemoving would make the controller retire a
	// healthy desired-running instance on a transient runtime CLI failure.
	var st runtime.Status
	inspectionFailures := 0
	for {
		if ctx.Err() != nil {
			return
		}
		var err error
		st, err = driver.Status(ctx, name)
		// A container running on cards the instance does not hold any more
		// (its allocator's job ended while the agent was away) is replaced.
		if err == nil && st.Exists && (!st.Running || rebound) {
			err = driver.Remove(ctx, name)
			if err == nil {
				st.Exists = false
			}
		}
		if err == nil {
			break
		}
		inspectionFailures++
		if inspectionFailures == 1 {
			e.log.Warn("container inspection or stale-container cleanup pending", "instance", spec.UUID, "container", name, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
	if st.Exists {
		if st.Running {
			// A running deterministic container is being adopted: after an
			// agent restart, or on any full state sync. An engine whose API
			// server is up may have served traffic, even when it is slow to
			// answer or answers 503, so repeating the cold sleep/wake prewarm
			// would cut its requests in flight. One still loading has no API
			// server yet and has served nothing; it stays under the startup
			// probe below, which prewarms it and learns its sleep level once
			// it turns healthy, as for a fresh start.
			e.mu.Lock()
			prewarmed := e.processOfLocked(spec.UUID).prewarmed
			e.mu.Unlock()
			if !prewarmed && (!spec.Sleepable || spec.Headless || !e.adoptedEngineLoading(ctx, spec)) {
				e.mu.Lock()
				e.processLocked(spec.UUID).prewarmed = true
				e.mu.Unlock()
			}
			e.collectAndPublishRuntimeObservation(ctx, spec, name, "", epoch)
			e.probeAndWatch(ctx, spec, name, epoch)
			return
		}
	}

	// Admission governs creation. A running container is adopted above using
	// its existing runtime contract, even if a newer policy rejects new launches.
	if err := e.validateTargetDesiredForDriver(spec, driver.Name()); err != nil {
		e.reportInjectionFailure(spec, err)
		return
	}
	if err := checkNamedVolumes(spec, driver); err != nil {
		e.failLaunch(spec, err, proto.ErrorMountVolumeUnsupported, proto.PhaseContainerPrepare, err.Error())
		return
	}
	if err := e.checkResourceLimits(ctx, spec, driver); err != nil {
		e.failLaunch(spec, err, proto.ErrorResourceLimitsRuntimeUnsupported, proto.PhaseContainerPrepare, err.Error())
		return
	}
	// A model path that is not there must fail the launch, not reach the
	// runtime: docker creates a missing bind-mount source as an empty
	// directory, so an unmounted NFS would otherwise start the engine on an
	// empty /model and leave a stray directory under the mount point. A
	// remount under way is waited out first, so the check sees the new mount.
	if !e.passStorageGate(ctx, spec) {
		return
	}
	if err := checkModelPaths(spec); err != nil {
		e.failLaunch(spec, err, proto.ErrorModelPathUnavailable, proto.PhaseContainerPrepare, err.Error())
		return
	}
	// A port taken since the server last saw this node's listeners fails
	// now, so the server picks another, instead of after the engine loaded
	// its weights and could not bind.
	if err := e.checkPorts(spec); err != nil {
		e.failLaunch(spec, err, proto.ErrorEnginePortRefused, proto.PhaseContainerPrepare, err.Error())
		return
	}

	// Pull the image unless it is already present locally (fast re-deploy; also
	// supports locally-built images that are not in any registry). The launch
	// reference is spec.Image except when a digest-pinned image was satisfied by
	// a mirror that pins the same digest.
	launchImage, ok := e.prepareImage(ctx, driver, spec, name)
	if !ok {
		return
	}
	ws.Image = launchImage

	if err := e.applyRuntimeAssets(&ws, spec); err != nil {
		e.failLaunch(spec, err, proto.ErrorRuntimeAssetPrepareFailed, proto.PhaseAssetPrepare, "runtime asset preparation failed: "+err.Error())
		return
	}
	if len(spec.RuntimeAssets) > 0 {
		e.report(proto.InstanceStatus{
			UUID: spec.UUID, State: proto.InstStarting, Phase: proto.PhaseAssetPrepare, Progress: 1,
			Message: "runtime assets are ready", RuntimeAssetDigests: runtimeAssetDigests(spec.RuntimeAssets),
		})
	}

	if err := e.applyPreStart(&ws, spec); err != nil {
		e.failLaunch(spec, err, proto.ErrorPreStartPrepareFailed, proto.PhaseContainerPrepare, "pre-start preparation failed: "+err.Error())
		return
	}

	if err := e.applyPeersFile(&ws, spec); err != nil {
		e.failLaunch(spec, err, proto.ErrorPeersFilePrepareFailed, proto.PhaseContainerPrepare, "peers file preparation failed: "+err.Error())
		return
	}

	if err := e.applyKVDiskMount(&ws, spec); err != nil {
		e.failLaunch(spec, err, proto.ErrorKVDiskPrepareFailed, proto.PhaseContainerPrepare, "KV disk tier preparation failed: "+err.Error())
		return
	}
	if err := e.applyManagedDirMounts(&ws, spec); err != nil {
		e.failLaunch(spec, err, proto.ErrorManagedDirPrepareFailed, proto.PhaseContainerPrepare, "managed directory preparation failed: "+err.Error())
		return
	}

	if err := e.applyDeviceInjectionForLaunch(ctx, &ws, spec.GPUIndexes, runtime.TargetOf(driver), spec.NNodes); err != nil {
		e.reportInjectionFailure(spec, err)
		return
	}
	if ok, reason := e.applyPartition(ctx, &ws, spec); !ok {
		failure := proto.RuntimeFailure{Code: proto.ErrorDGPUPartitionFailed, Phase: proto.PhaseContainerPrepare, Detail: reason}
		if err := e.cleanupPartitionState(spec.UUID); err != nil {
			e.reportCleanupPending(spec.UUID, failure, reason+"; partition cleanup pending: "+err.Error(), nil)
		} else {
			e.reportFailed(spec.UUID, failure, reason, failedStatus{})
		}
		return
	}
	e.mu.Lock()
	current, desired := e.desiredLocked(spec.UUID)
	tracked := e.inFlightLocked(spec.UUID)
	currentEpoch := e.runtimeEpoch[spec.UUID] == epoch
	e.mu.Unlock()
	if tracked && (!desired || current.DesiredState == "stopped" || !currentEpoch) {
		return // The in-flight goroutine will acknowledge teardown after it exits.
	}
	e.waitForCardChecks(ctx, spec.UUID, spec.GPUIdents)
	for _, note := range ws.PreparationNotes {
		e.reportStateProgress(spec, proto.InstStarting, name, "", note, proto.PhaseContainerPrepare, 0, 0, 0, 0)
	}
	// The container created here is a new engine process: nothing learned
	// about an earlier process under this UUID holds for it, however that one
	// went (ADR 0066).
	e.forgetProcess(spec.UUID)
	e.renewLogMask(spec)
	e.reportStateProgress(spec, proto.InstStarting, name, "", "preparing container", proto.PhaseContainerPrepare, 0, 0, 0, 0)
	runDone := make(chan struct {
		id  string
		err error
	}, 1)
	var runProgressMu sync.Mutex
	runPhase, runMessage := "container_start", "starting container"
	go func() {
		var id string
		var err error
		if progressDriver, ok := driver.(runtime.RunProgressDriver); ok {
			id, err = progressDriver.RunWithProgress(ctx, ws, func(phase, message string) {
				runProgressMu.Lock()
				runPhase, runMessage = phase, message
				runProgressMu.Unlock()
				e.reportStateProgress(spec, proto.InstStarting, name, "", message, phase, 0, 0, 0, 0)
			})
		} else {
			id, err = driver.Run(ctx, ws)
		}
		runDone <- struct {
			id  string
			err error
		}{id: id, err: err}
	}()
	ticker := time.NewTicker(5 * time.Second)
	var runResult struct {
		id  string
		err error
	}
	for {
		select {
		case runResult = <-runDone:
			ticker.Stop()
			goto runFinished
		case <-ticker.C:
			runProgressMu.Lock()
			phase, message := runPhase, runMessage
			runProgressMu.Unlock()
			// The heartbeat repeats the current phase verbatim. Stamping the
			// elapsed time into it would make every tick a different message,
			// which is what turned a quiet container start into an event row
			// per tick; how long a phase has lasted is derivable from the
			// timestamps the control plane already stores.
			e.reportStateProgress(spec, proto.InstStarting, name, "", message, phase, 0, 0, 0, 0)
		}
	}
runFinished:
	id, err := runResult.id, runResult.err
	if err != nil {
		e.failAfterContainer(ctx, spec, proto.RuntimeFailure{Code: proto.ErrorContainerRunFailed, Phase: proto.PhaseContainerLaunch, Detail: err.Error()}, "run failed: "+err.Error())
		return
	}
	e.collectAndPublishRuntimeObservation(ctx, spec, id, id, epoch)
	e.probeAndWatchStartup(ctx, spec, id, epoch, true)
}

func (e *Engine) invalidateRuntimeEpochLocked(uuid string) {
	e.cancelHealthProbeLocked(uuid)
	e.nextRuntimeEpoch++
	e.runtimeEpoch[uuid] = e.nextRuntimeEpoch
	e.clearServingEpochLocked(uuid)
}

func runtimeAssetDigests(assets []proto.RuntimeAsset) []string {
	seen := make(map[string]struct{}, len(assets))
	for _, asset := range assets {
		if digest := strings.ToLower(strings.TrimSpace(asset.SHA256)); digest != "" {
			seen[digest] = struct{}{}
		}
	}
	digests := make([]string, 0, len(seen))
	for digest := range seen {
		digests = append(digests, digest)
	}
	sort.Strings(digests)
	return digests
}
