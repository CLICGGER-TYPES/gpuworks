package engine

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
)

func (e *Engine) applyDeviceInjection(ws *runtime.WorkloadSpec, indexes []int) error {
	return e.applyDeviceInjectionForDriver(ws, indexes, runtime.TargetOf(e.Driver()))
}

func (e *Engine) applyDeviceInjectionForDriver(ws *runtime.WorkloadSpec, indexes []int, target runtime.Target) error {
	return e.applyDeviceInjectionForLaunch(context.Background(), ws, indexes, target, 1)
}

func (e *Engine) applyDeviceInjectionForLaunch(ctx context.Context, ws *runtime.WorkloadSpec, indexes []int, target runtime.Target, nNodes int) error {
	if e.prober == nil {
		return nil
	}
	if len(indexes) == 0 {
		if accelerator.RequiresDeviceSelection(e.prober.Vendor()) {
			return gpu.DeviceSelectionError(e.prober.Vendor())
		}
		if inj, ok := gpu.UngrantedLaunch(e.prober, target); ok {
			applyRuntimeInjection(ws, inj, nil, target)
		}
		return nil
	}
	inj := gpu.ResolveInjection(ctx, e.prober, gpu.InjectionRequest{Indexes: indexes, Runtime: target, NNodes: nNodes, DockerArgs: ws.DockerArgs, Env: ws.Env})
	if inj.Failure != nil {
		return &gpu.InjectionError{Failure: *inj.Failure, Reason: inj.UnsupportedReason}
	}
	if inj.UnsupportedReason != "" {
		return fmt.Errorf("accelerator runtime unavailable: %s", inj.UnsupportedReason)
	}
	applyRuntimeInjection(ws, inj, indexes, target)
	return nil
}

// applyRuntimeInjection applies only a fully validated injection. Unsets and
// additions are built on copies, then committed together so callers never see
// a partially applied device selection.
func applyRuntimeInjection(ws *runtime.WorkloadSpec, inj gpu.RuntimeInjection, indexes []int, target runtime.Target) {
	updated := *ws
	env := make(map[string]string, len(ws.Env)+len(inj.Env))
	for key, value := range ws.Env {
		env[key] = value
	}
	for _, key := range inj.ClearEnv {
		delete(env, key)
	}
	for key, value := range inj.Env {
		// NVIDIA Container Toolkit uses the host device IDs from --gpus to
		// construct a compact container-visible inventory. Reusing the host
		// indexes in CUDA_VISIBLE_DEVICES then hides non-zero selected cards
		// (for example host device 1 is CUDA device 0 inside a one-card
		// container). That holds wherever a container sees only the devices
		// it was granted. Where it sees the host's, the physical indexes
		// supplied by the prober stand.
		if key == "CUDA_VISIBLE_DEVICES" && target.View == runtime.ViewGranted && len(inj.Grant.ToolkitDevices) > 0 {
			value = compactDeviceIndexes(len(indexes))
		}
		env[key] = value
	}
	updated.Env = env

	// What the grant replaces among the workload's own options is left out
	// where they are read (WorkloadSpec.OwnDockerArgs).
	updated.Grant = inj.Grant
	if len(inj.Mounts) > 0 {
		mounts := append([]runtime.Mount(nil), ws.Mounts...)
		for _, mount := range inj.Mounts {
			mounts = append(mounts, runtime.Mount{Source: mount.Source, Target: mount.Target, ReadOnly: mount.ReadOnly})
		}
		updated.Mounts = mounts
	}
	*ws = updated
}

func compactDeviceIndexes(count int) string {
	indexes := make([]string, count)
	for index := range indexes {
		indexes[index] = strconv.Itoa(index)
	}
	return strings.Join(indexes, ",")
}

func (e *Engine) runContainerOnce(ctx context.Context, driver runtime.Driver, spec proto.InstanceDesiredState, name string, ws runtime.WorkloadSpec) (string, error) {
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
	defer ticker.Stop()
	for {
		select {
		case runResult := <-runDone:
			return runResult.id, runResult.err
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
}

func (e *Engine) runContainerWithFallback(ctx context.Context, driver runtime.Driver, spec proto.InstanceDesiredState, name string, ws *runtime.WorkloadSpec) (string, error) {
	id, err := e.runContainerOnce(ctx, driver, spec, name, *ws)
	if err == nil {
		return id, nil
	}
	target := runtime.TargetOf(driver)
	fallbackInj, ok := gpu.ResolveLaunchFallback(e.prober, gpu.InjectionRequest{
		Indexes:    spec.GPUIndexes,
		Runtime:    target,
		NNodes:     spec.NNodes,
		DockerArgs: ws.DockerArgs,
		Env:        ws.Env,
	}, ws.Grant, err)
	if !ok {
		return id, err
	}
	if e.log != nil {
		e.log.Warn("preferred accelerator runtime failed; retrying with plain runtime device passthrough",
			"uuid", spec.UUID, "failed_runtime", ws.Grant.RuntimeClass, "fallback_runtime", fallbackInj.Grant.RuntimeClass, "err", err)
	}
	e.reportStateProgress(spec, proto.InstStarting, name, "", "preferred accelerator runtime failed; falling back to plain runtime device passthrough", proto.PhaseContainerPrepare, 0, 0, 0, 0)
	_ = driver.Stop(ctx, name)
	_ = driver.Remove(ctx, name)
	applyRuntimeInjection(ws, fallbackInj, spec.GPUIndexes, target)
	return e.runContainerOnce(ctx, driver, spec, name, *ws)
}
