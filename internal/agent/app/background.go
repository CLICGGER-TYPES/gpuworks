package app

import (
	"context"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/collector"
	"gpuworks.ai/gpuworks/internal/agent/dgpucache"
	"gpuworks.ai/gpuworks/internal/agent/engine"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/proto"
)

// StartBackground runs the metrics collector and per-instance log shippers for
// the lifetime of the agent process. Emissions route through the currently
// bound connection sender and are dropped while offline (the server re-derives
// on reconnect; metrics are best-effort).
//
// stopped closes once the part of that work that writes the agent's state
// directory after ctx ends has returned: the node-log follower, which saves
// its position as its stream ends. An agent has not stopped before then
// (Agent.Run waits for it), and whoever owns the state directory must not
// take it away earlier.
func (n *NodeRuntime) StartBackground(ctx context.Context, nodeUUID string) (stopped <-chan struct{}) {
	followerStopped := make(chan struct{})
	emit := func(t string, d any) { n.link.emit(n.log, n.logWork(), t, d) }
	col := collector.New(nodeUUID, n.prober, func() []collector.RunningInstance { return runningInstances(n.engine) }, func(b proto.MetricBatch) {
		emit(proto.TMetrics, b)
	}, n.log)
	col.SetModelsRoot(n.ModelsRoot())
	col.SetDCGMProbe(gpu.NewDCGMProbe(n.cardWork().dcgmMode))
	col.SetSimulatedHost(n.host)
	runCollector := n.collectorRunner
	if runCollector == nil {
		runCollector = func(ctx context.Context, col *collector.Collector) { col.Run(ctx) }
	}
	go runCollector(ctx, col)
	go n.storageWork().run(ctx, emit, n.modelWork().retryParkedModelFile)
	go n.imageWork().runArchiveSweep(ctx)
	n.cardWork().startCardSmoke(ctx)
	n.cardWork().startXidWatch(ctx)
	logs := n.logWork()
	if logs.journal == nil {
		logs.journal = journald{}
	}
	// A simulated node's host is not the machine it stands for: its logs
	// are not that machine's to ship.
	if n.host.ShipsHostLogs() {
		go func() {
			defer close(followerStopped)
			logs.shipNodeLogs(ctx)
		}()
	} else {
		close(followerStopped)
	}
	go logs.shipSelfLogs(ctx)
	go logs.retryLogs(ctx, logRetryInterval)
	if n.engine != nil {
		go logs.shipLogs(ctx)
		// Startup probes stop looking once an instance runs; this reports a
		// container that exits afterwards so the controller can rebuild it.
		go n.engine.RunLivenessMonitor(ctx)
		go n.runtimeWork().watchRuntimeFallback(ctx)
		// The KV disk tier's capacity is the node's to enforce: vLLM's
		// filesystem tier never deletes anything. One sweeper covers every
		// deployment on this node and reports each directory's usage through
		// the same metric channel as the collector.
		go engine.NewKVDiskSweeper(nodeUUID, n.engine.KVDiskTargets, func(samples []proto.MetricSample) {
			emit(proto.TMetrics, proto.MetricBatch{Samples: samples})
		}, n.log).Run(ctx)
	}
	return followerStopped
}

// backgroundStopWait bounds how long a stopping agent waits for
// StartBackground's stopped: the follower's stream ends with the agent's
// context (journalctl is killed), and saving the position is one small file.
const backgroundStopWait = 5 * time.Second

// waitStopped waits for stopped (nil: nothing was started) up to limit, and
// reports whether it closed.
func waitStopped(stopped <-chan struct{}, limit time.Duration) bool {
	if stopped == nil {
		return true
	}
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-stopped:
		return true
	case <-timer.C:
		return false
	}
}

// runningInstances adapts engine specs for the collector.
func runningInstances(eng *engine.Engine) []collector.RunningInstance {
	if eng == nil {
		return nil
	}
	var out []collector.RunningInstance
	for _, s := range eng.MetricSpecs() {
		out = append(out, collector.RunningInstance{
			UUID: s.UUID, APIPort: s.APIPort, MetricsPort: s.MetricsPort, Engine: s.Engine,
			MetricPath: s.MetricPath, MetricPrefix: s.MetricPrefix, MetricMap: s.MetricMap, Observation: s.Observation,
			GPUIndexes:    s.GPUIndexes,
			DGPUUsage:     func() ([]dgpucache.DeviceUsage, bool, error) { return eng.DGPUUsage(s) },
			DeploymentID:  s.DeploymentID,
			Authorization: s.EngineAuthorization(),
		})
	}
	return out
}
