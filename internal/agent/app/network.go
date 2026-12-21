package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"

	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/perftest"
	"gpuworks.ai/gpuworks/internal/agent/ucxnetlink"
	"gpuworks.ai/gpuworks/internal/proto"
)

// nodeNetwork owns the node's network probes, TCP/RDMA bandwidth benchmarks,
// accelerator port pings, and UCX netlink monitor (ADR 0066).
type nodeNetwork struct {
	wired          sync.Once
	deps           networkDeps
	benchOnce      sync.Once
	netBench       *netBenchManager
	perftest       perftest.Runner
	ucxNetlinkOnce sync.Once
	ucxNetlink     *ucxnetlink.Monitor
}

type networkDeps struct {
	log    func() *slog.Logger
	prober func() gpu.Prober
}

func (n *NodeRuntime) networkWork() *nodeNetwork {
	n.networkOps.wired.Do(func() {
		n.networkOps.deps = networkDeps{
			log:    func() *slog.Logger { return n.log },
			prober: func() gpu.Prober { return n.prober },
		}
	})
	return &n.networkOps
}

func (w *nodeNetwork) benchManager() *netBenchManager {
	w.benchOnce.Do(func() {
		if w.netBench == nil {
			w.netBench = newNetBenchManager()
		}
	})
	return w.netBench
}

var networkHandlers = map[string]func(*nodeNetwork, context.Context, json.RawMessage) (any, error){
	proto.RPCNetProbe:        (*nodeNetwork).rpcNetProbe,
	proto.RPCNetBenchStart:   (*nodeNetwork).rpcNetBenchStart,
	proto.RPCNetBenchStop:    (*nodeNetwork).rpcNetBenchStop,
	proto.RPCRDMABenchServe:  (*nodeNetwork).rpcRDMABenchServe,
	proto.RPCRDMABenchRun:    (*nodeNetwork).rpcRDMABenchRun,
	proto.RPCAcceleratorPing: (*nodeNetwork).rpcAcceleratorPing,
}

func (w *nodeNetwork) handler(method string) func(context.Context, json.RawMessage) (any, error) {
	if handle := networkHandlers[method]; handle != nil {
		return func(ctx context.Context, raw json.RawMessage) (any, error) { return handle(w, ctx, raw) }
	}
	return nil
}
