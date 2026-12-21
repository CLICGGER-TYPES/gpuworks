package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	goruntime "runtime"
	"strings"

	"gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/agent/engine"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/agent/runtime/hostproc"
	"gpuworks.ai/gpuworks/internal/proto"
)

// Bind attaches the current connection's sender.
func (n *NodeRuntime) Bind(send conn.SendFunc) {
	n.link.bind(send, n.logWork().flushLogs)
}

// Unbind detaches on disconnect.
func (n *NodeRuntime) Unbind() { n.link.unbind() }

// modelFileProgressKey is the progress gate key of one model file task.
func modelFileProgressKey(key string) string { return "modelfile\x00" + key }

// OnStateSync applies a full desired state (server replayed on connect).
func (n *NodeRuntime) OnStateSync(ctx context.Context, ds proto.DesiredState) {
	n.modelWork().refuseModelFiles(n.host.ConfineState(&ds))
	n.log.Info("desired state sync", "instances", len(ds.Instances), "model_files", len(ds.ModelFiles))
	if strings.TrimSpace(ds.RuntimePreference) != "" {
		if err := n.runtimeWork().applyRuntimePreference(ctx, ds.RuntimePreference, true); err != nil {
			n.log.Warn("runtime preference could not be applied", "preference", ds.RuntimePreference, "err", err)
		}
	}
	n.shared.setNetwork(ds.Network)
	if n.servingForward != nil {
		n.servingForward.apply(ds.Network.ServingIP)
	}
	n.shared.setRegistryAuth(ds.RegistryAuth)
	n.runtimeWork().applyRuntimeProxy()
	if ds.ModelsRoot != "" {
		n.shared.setModelsRoot(ds.ModelsRoot)
	}
	n.storageWork().apply(ds.Storages)
	n.imageWork().replaceCatalog(ds.ImageRefs)
	if n.engine != nil {
		n.engine.SetDesiredFull(ctx, ds.Instances)
		// After the desired set is known, so a group an instance still
		// mounts is kept (ADR 0077).
		n.engine.ReleaseManagedDirGroups(ds.ReleasedDirGroups)
		// The orphan sweep is opt-in (server orphan_cleanup setting). Its
		// name-prefix ownership is not cluster-scoped: with the sweep on by
		// default, any second gpuworks agent sharing this container runtime —
		// a test agent, a leftover binary — would delete this node's
		// production instances on its first state sync.
		if !ds.OrphanCleanup {
			n.log.Debug("orphan container cleanup disabled by server setting")
		} else if err := n.engine.CleanupOrphans(ctx, listContainers(n.runtimeDriver())); err != nil {
			// Leftover containers keep their disk and, when still running, their
			// GPU, so a failed sweep has to be visible on the agent side; there is
			// no per-instance report for a container no deployment refers to.
			n.log.Warn("orphan container cleanup failed; leaked containers may remain", "driver", n.RuntimeDriverName(), "err", err)
		}
	} else {
		n.runtimeWork().choice.answerWithoutRuntime(n.log, ds.Instances, nil, func(st proto.InstanceStatus) {
			n.link.reportInstance(n.log, n.logWork(), n.cardWork().recheckCardsAfterStartFailure, st)
		})
	}
	if b := n.benchWork(); b != nil {
		b.SetDesiredFull(ctx, ds.Benchmarks)
	}
	// After the desired instances are known: a differing accelerator
	// choice is applied only when none of them runs.
	n.cardWork().applyAcceleratorPreference(ds.AcceleratorPreference)
	// A full state lists every model file the node should have; a task parked
	// for its storage that is not among them was withdrawn.
	models := n.modelWork()
	models.withdrawUnlistedDownloads(ds.ModelFiles)
	models.pruneWaiting(ds.ModelFiles)
	for _, mf := range ds.ModelFiles {
		models.reconcileModelFile(ctx, mf)
	}
}

// OnStateUpdate applies an incremental update.
func (n *NodeRuntime) OnStateUpdate(ctx context.Context, su proto.StateUpdate) bool {
	n.modelWork().refuseModelFiles(n.host.ConfineUpdate(&su))
	imageRefsChanged := false
	if su.Network != nil {
		n.shared.setNetwork(*su.Network)
		if n.servingForward != nil {
			n.servingForward.apply(su.Network.ServingIP)
		}
		n.runtimeWork().applyRuntimeProxy()
	}
	if su.ModelsRoot != "" {
		n.shared.setModelsRoot(su.ModelsRoot)
	}
	if su.ImageRefs != nil {
		imageRefsChanged = n.imageWork().updateCatalog(su.ImageRefs)
	}
	if n.engine != nil {
		n.engine.ApplyUpdate(ctx, su.Instances, su.RemovedInstances)
		n.engine.UpdateObservations(su.Observations)
		n.engine.ReleaseManagedDirDeployments(su.ReleasedDirDeployments)
	} else {
		n.runtimeWork().choice.answerWithoutRuntime(n.log, su.Instances, su.RemovedInstances, func(st proto.InstanceStatus) {
			n.link.reportInstance(n.log, n.logWork(), n.cardWork().recheckCardsAfterStartFailure, st)
		})
	}
	if b := n.benchWork(); b != nil {
		b.ApplyUpdate(ctx, su.Benchmarks, su.RemovedBenchmarks)
	}
	models := n.modelWork()
	for _, mf := range su.ModelFiles {
		models.reconcileModelFile(ctx, mf)
	}
	return imageRefsChanged
}

// StatusSnapshot is consumed opportunistically by conn.reportStatus. Keeping
// it outside conn preserves the lightweight connection package and lets older
// test handlers continue to implement the original interface unchanged.
func (n *NodeRuntime) StatusSnapshot(ctx context.Context, refs []string) ([]proto.ImagePresence, []proto.PathUsage) {
	return n.imageWork().presence(ctx, refs), nodePathUsage(n.ModelsRoot(), n.stateDir, n.runtimeDriver(), n.engine, n.storageWork())
}

// nodePathUsage measures the paths the node depends on: the models root, the
// container data roots (on a Mac the environment packages instead) and the
// storages.
func nodePathUsage(models, stateDir string, driver runtime.Driver, eng *engine.Engine, storage *storageRuntime) []proto.PathUsage {
	if models == "" {
		models = "/models"
	}
	paths := []proto.PathUsage{statAgentOwnedPath("models", models)}
	if goruntime.GOOS == "darwin" {
		// A Mac runs engines from environment packages; it has neither
		// runveil's root nor a Docker data root.
		paths = append(paths, statAgentOwnedPath(hostproc.DriverName, hostproc.EnvsDir(stateDir)))
	} else {
		paths = append(paths, statAgentOwnedPath("udocker", filepath.Join(stateDir, "udocker")))
		// A stand-in named after docker owns no Docker data root, and the
		// host's is not this node's runtime disk.
		if standIn, ok := driver.(runtime.ImageStoreRooter); !ok || standIn.ImageStoreRoot() != "" {
			paths = append(paths, statManagedPath("docker", "/var/lib/docker"))
		}
	}
	if eng != nil {
		if root := eng.ManagedDirRoot(); root != "" {
			paths = append(paths, managedDirUsage(root, paths))
		}
	}
	return append(paths, storage.pathUsage()...)
}

// OnRPC handles short-action RPCs by delegating to each owner's static handler
// table (ADR 0066).
func (n *NodeRuntime) OnRPC(ctx context.Context, method string, params json.RawMessage) (any, error) {
	for _, lookup := range []func(string) func(context.Context, json.RawMessage) (any, error){
		n.imageWork().handler,
		n.modelWork().handler,
		n.storageWork().handler,
		(&nodePaths{}).handler,
		n.doctorWork().handler,
		n.platformWork().handler,
		n.networkWork().handler,
		n.benchWork().handler,
		n.relayWork().handler,
		n.runtimeWork().handler,
		n.logWork().handler,
		n.cardWork().handler,
	} {
		if handle := lookup(method); handle != nil {
			return handle(ctx, params)
		}
	}
	return nil, errUnknownRPC(method)
}
