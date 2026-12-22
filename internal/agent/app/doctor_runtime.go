package app

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"

	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/gpu/cardsmoke"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
)

// nodeDoctor owns the doctor RPC and its single-flight guard so at most one
// diagnosis runs on a node at a time (ADR 0066).
type nodeDoctor struct {
	wired sync.Once
	deps  doctorDeps
	// running lets one diagnosis run at a time. A second one would only queue
	// more checks on a driver the first may be stuck in.
	running atomic.Bool
}

type doctorDeps struct {
	prober       func() gpu.Prober
	driver       func() runtime.Driver
	stateDir     func() string
	pathUsage    func() []proto.PathUsage
	cardsInUse   func() (map[string]bool, bool)
	foreignCards func(ident string) bool
	runtimeCheck func(vendor string) (gpu.HostRuntimeCheck, bool)
	smokeRunner  func() *cardsmoke.Runner
	heldFindings func([]proto.GPUInfo)
}

func (n *NodeRuntime) doctorWork() *nodeDoctor {
	n.doctor.wired.Do(func() {
		n.doctor.deps = doctorDeps{
			prober:   func() gpu.Prober { return n.prober },
			driver:   n.runtimeDriver,
			stateDir: func() string { return n.stateDir },
			pathUsage: func() []proto.PathUsage {
				return nodePathUsage(n.ModelsRoot(), n.stateDir, n.runtimeDriver(), n.engine, n.storageWork())
			},
			cardsInUse:   func() (map[string]bool, bool) { return cardSet(n.cardWork().cardsInUse()) },
			foreignCards: func(ident string) bool { return n.cardWork().occupancy.foreign(ident) },
			runtimeCheck: func(vendor string) (gpu.HostRuntimeCheck, bool) { return n.cardWork().cardRuntimeCheck(vendor) },
			smokeRunner:  func() *cardsmoke.Runner { return n.cardWork().smoke.Load().runnerOrNil() },
			heldFindings: func(gpus []proto.GPUInfo) { n.cardWork().applyHeldHardwareFindings(gpus) },
		}
	})
	return &n.doctor
}

var doctorHandlers = map[string]func(*nodeDoctor, context.Context, json.RawMessage) (any, error){
	proto.RPCNodeDoctor: (*nodeDoctor).rpcNodeDoctor,
}

func (d *nodeDoctor) handler(method string) func(context.Context, json.RawMessage) (any, error) {
	if handle := doctorHandlers[method]; handle != nil {
		return func(ctx context.Context, raw json.RawMessage) (any, error) { return handle(d, ctx, raw) }
	}
	return nil
}

func (d *nodeDoctor) rpcNodeDoctor(ctx context.Context, _ json.RawMessage) (any, error) {
	if !d.running.CompareAndSwap(false, true) {
		return nil, errors.New("a diagnosis is already running on this node; wait for it to finish")
	}
	defer d.running.Store(false)
	ctx, cancel := context.WithTimeout(ctx, doctorBudget)
	defer cancel()
	ctx = withDoctorCardsInUse(ctx, d.deps.cardsInUse)
	ctx = withDoctorForeignCards(ctx, d.deps.foreignCards)
	ctx = withDoctorRuntimeCheck(ctx, d.deps.runtimeCheck)
	smoke := d.deps.smokeRunner()
	ctx = withDoctorAttempts(ctx, smoke.Begin)
	ctx = withDoctorOutcomes(ctx, smoke.Record)
	ctx = withDoctorHeldFindings(ctx, d.deps.heldFindings)
	return buildDoctorReportForNode(ctx, d.deps.prober(), d.pathUsage(), d.deps.stateDir(), d.deps.driver()), nil
}

// pathUsage is the paths the node reports for capacity plus the agent's own
// directory, which the runtime executes from and the doctor checks too.
func (d *nodeDoctor) pathUsage() []proto.PathUsage {
	paths := d.deps.pathUsage()
	stateDir := d.deps.stateDir()
	if stateDir == "" {
		return paths
	}
	return append(paths, statAgentOwnedPath(doctorKindAgent, stateDir))
}
