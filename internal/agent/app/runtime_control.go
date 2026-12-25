package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"

	"gpuworks.ai/gpuworks/internal/agent/engine"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
)

// nodeRuntimeControl owns which container runtime the node uses, whether it
// can hand containers the cards, auto-detection fallback tracking, and the
// Docker daemon's proxy (ADR 0066).
type nodeRuntimeControl struct {
	wired    sync.Once
	deps     runtimeControlDeps
	switchMu sync.Mutex
	choice   runtimeChoice
	proxy    runtimeProxyManager
	gpu      runtimeGPUVerdict
}

type runtimeControlDeps struct {
	log                func() *slog.Logger
	stateDir           func() string
	kubeNode           func() bool
	serverURL          func() string
	prober             func() gpu.Prober
	engine             func() *engine.Engine
	driver             func() runtime.Driver
	driverName         func() string
	configuredNetwork  func() proto.NetworkConfig
	setPartitionDriver func(runtime.Driver)
}

func (n *NodeRuntime) runtimeWork() *nodeRuntimeControl {
	n.runtimeCtl.wired.Do(func() {
		n.runtimeCtl.deps = runtimeControlDeps{
			log:                func() *slog.Logger { return n.log },
			stateDir:           func() string { return n.stateDir },
			kubeNode:           func() bool { return n.kubeNode },
			serverURL:          func() string { return n.serverURL },
			prober:             func() gpu.Prober { return n.prober },
			engine:             func() *engine.Engine { return n.engine },
			driver:             n.runtimeDriver,
			driverName:         n.RuntimeDriverName,
			configuredNetwork:  n.shared.configuredNetwork,
			setPartitionDriver: func(d runtime.Driver) { n.cardWork().setPartitionDriver(d) },
		}
	})
	return &n.runtimeCtl
}

var runtimeHandlers = map[string]func(*nodeRuntimeControl, context.Context, json.RawMessage) (any, error){
	proto.RPCNodeSetRuntime: (*nodeRuntimeControl).rpcNodeSetRuntime,
	proto.RPCRuntimeRestart: (*nodeRuntimeControl).rpcRuntimeRestart,
}

func (r *nodeRuntimeControl) handler(method string) func(context.Context, json.RawMessage) (any, error) {
	if handle := runtimeHandlers[method]; handle != nil {
		return func(ctx context.Context, raw json.RawMessage) (any, error) { return handle(r, ctx, raw) }
	}
	return nil
}

func (r *nodeRuntimeControl) rpcNodeSetRuntime(ctx context.Context, params json.RawMessage) (any, error) {
	var req struct {
		Runtime string `json:"runtime"`
	}
	if err := json.Unmarshal(params, &req); err != nil {
		return nil, fmt.Errorf("decode runtime request: %w", err)
	}
	if err := r.applyRuntimePreference(ctx, req.Runtime, false); err != nil {
		return nil, err
	}
	return map[string]string{"runtime": r.deps.driverName()}, nil
}

func (r *nodeRuntimeControl) setProxy(proxy runtimeProxyManager) {
	r.proxy = proxy
}
