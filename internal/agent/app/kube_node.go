package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/agent/runtime/kube"
	"gpuworks.ai/gpuworks/internal/agent/slurm"
	"gpuworks.ai/gpuworks/internal/proto"
)

// nodePlatform owns the node's relationship with its host allocator
// (Kubernetes or Slurm): cached cordon state, kube RPCs, kube settings, and
// NVIDIA pod isolation checks (ADR 0066).
type nodePlatform struct {
	wired sync.Once
	deps  platformDeps
	// cordonLast is the last cordon state a kube node read from its API
	// server, restated when a round cannot ask.
	cordonMu   sync.Mutex
	cordonLast bool
}

type platformDeps struct {
	log         func() *slog.Logger
	driver      func() runtime.Driver
	slurmLeaser func() *slurm.Leaser
}

func (n *NodeRuntime) platformWork() *nodePlatform {
	n.platform.wired.Do(func() {
		n.platform.deps = platformDeps{
			log:         func() *slog.Logger { return n.log },
			driver:      n.runtimeDriver,
			slurmLeaser: func() *slurm.Leaser { return n.cardWork().slurmLeaser() },
		}
	})
	return &n.platform
}

var platformHandlers = map[string]func(*nodePlatform, context.Context, json.RawMessage) (any, error){
	proto.RPCKubeNodeExists:    (*nodePlatform).rpcKubeNodeExists,
	proto.RPCKubeNodesSelected: (*nodePlatform).rpcKubeNodesSelected,
}

func (p *nodePlatform) handler(method string) func(context.Context, json.RawMessage) (any, error) {
	if handle := platformHandlers[method]; handle != nil {
		return func(ctx context.Context, raw json.RawMessage) (any, error) { return handle(p, ctx, raw) }
	}
	return nil
}

// SchedulerState adds to a status report what the node's own scheduler says
// about taking work: a Kubernetes node's cordon (false on any other runtime,
// and when the API server cannot be asked, so the server keeps the node as it
// was rather than act on a guess) and, on a node whose cards Slurm allocates,
// whether Slurm will start jobs there (slurm.Leaser.NodeState).
func (n *NodeRuntime) SchedulerState(ctx context.Context, sys *proto.SysInfo) {
	n.platformWork().schedulerState(ctx, sys)
}

func (p *nodePlatform) schedulerState(ctx context.Context, sys *proto.SysInfo) {
	if d, ok := p.deps.driver().(interface {
		Unschedulable(context.Context) (bool, error)
	}); ok {
		v, err := d.Unschedulable(ctx)
		p.cordonMu.Lock()
		if err != nil {
			p.deps.log().Debug("kubernetes node state unavailable", "err", err)
			v = p.cordonLast
		}
		p.cordonLast = v
		p.cordonMu.Unlock()
		sys.KubeUnschedulable = v
	}
	if l := p.deps.slurmLeaser(); l != nil {
		sys.SlurmNode, sys.SlurmUnavailable, sys.SlurmReason = l.NodeState(ctx)
	}
}

func (p *nodePlatform) rpcKubeNodesSelected(ctx context.Context, params json.RawMessage) (any, error) {
	d, ok := p.deps.driver().(*kube.Driver)
	if !ok {
		return nil, fmt.Errorf("%s: this node does not run on Kubernetes", proto.RPCKubeNodesSelected)
	}
	var req proto.KubeNodesSelectedParams
	if err := json.Unmarshal(params, &req); err != nil {
		return nil, fmt.Errorf("decode %s: %w", proto.RPCKubeNodesSelected, err)
	}
	selected, err := d.NodesSelected(ctx, req.NodeNames, req.Selector, req.PoolLabel, req.PoolIDs)
	if err != nil {
		return nil, err
	}
	return proto.KubeNodesSelectedResult{Selected: selected}, nil
}

func (p *nodePlatform) rpcKubeNodeExists(ctx context.Context, params json.RawMessage) (any, error) {
	d, ok := p.deps.driver().(*kube.Driver)
	if !ok {
		return nil, fmt.Errorf("%s: this node does not run on Kubernetes", proto.RPCKubeNodeExists)
	}
	var req proto.KubeNodeExistsParams
	if err := json.Unmarshal(params, &req); err != nil {
		return nil, fmt.Errorf("decode %s: %w", proto.RPCKubeNodeExists, err)
	}
	exists, err := d.NodeExists(ctx, req.NodeName)
	if err != nil || !exists {
		return proto.KubeNodeExistsResult{Exists: exists}, err
	}
	agent, err := d.AgentOn(ctx, req.NodeName)
	if err != nil {
		return nil, err
	}
	return proto.KubeNodeExistsResult{Exists: true, Agent: &agent}, nil
}

// OnKubeSettings applies the cluster entry's settings the server pushed
// (idle return of borrowed cards, the NVIDIA RuntimeClass of the instance
// pods started from now on) without a restart. A node that does not run on
// Kubernetes ignores them.
func (n *NodeRuntime) OnKubeSettings(ctx context.Context, s proto.KubeSettings) {
	n.platformWork().onKubeSettings(ctx, s)
}

func (p *nodePlatform) onKubeSettings(ctx context.Context, s proto.KubeSettings) {
	d, ok := p.deps.driver().(*kube.Driver)
	if !ok {
		return
	}
	d.ApplySettings(ctx, kube.IdleReturnOf(s.IdleReturnSeconds), s.RuntimeClass)
}

// NVIDIAIsolation is how strictly this Kubernetes node keeps its NVIDIA
// instance pods to their own card, reported with its status; nil while it is
// strict, on any other runtime, and when the node has no NVIDIA card.
func (n *NodeRuntime) NVIDIAIsolation(ctx context.Context) *proto.NVIDIAIsolation {
	return n.platformWork().nvidiaIsolation(ctx)
}

func (p *nodePlatform) nvidiaIsolation(ctx context.Context) *proto.NVIDIAIsolation {
	d, ok := p.deps.driver().(*kube.Driver)
	if !ok {
		return nil
	}
	return d.NVIDIAIsolation(ctx)
}
