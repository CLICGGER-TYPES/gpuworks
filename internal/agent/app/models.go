package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"

	"gpuworks.ai/gpuworks/internal/agent/hostsim"
	agentmodelsync "gpuworks.ai/gpuworks/internal/agent/modelsync"
	"gpuworks.ai/gpuworks/internal/agent/registryprobe"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/pkg/modelrepo"
)

// nodeModels owns model file downloads, same-node storage copies, peer model
// sync transfers, model eviction, and source probing, together with its locks
// (ADR 0066).
type nodeModels struct {
	wired sync.Once
	deps  modelDeps

	// dlMu guards active downloads/copies and cancellation tombstones.
	dlMu          sync.Mutex
	downloading   map[string]*modelDownload
	stoppedCopies map[string]string
	// stoppedDownloads fences canceled attempts across retries and stale replays.
	stoppedDownloads map[string]map[string]bool

	// syncMu guards active peer model sync receivers.
	syncMu     sync.Mutex
	modelSyncs map[string]*activeModelSync
}

type modelDeps struct {
	log           func() *slog.Logger
	stateDir      func() string
	modelsRoot    func() string
	network       func() proto.NetworkConfig
	modelLogins   func() []modelrepo.Login
	registries    func() *registryprobe.Prober
	storage       func() *storageRuntime
	emit          func(string, any)
	progress      func() *progressGate
	captureEpoch  func() uint64
	phaseReporter func(enabled bool, id, transport string) func(string)
}

func (n *NodeRuntime) modelWork() *nodeModels {
	n.models.wired.Do(func() {
		n.models.wire(modelDeps{
			log:          func() *slog.Logger { return n.log },
			stateDir:     func() string { return n.stateDir },
			modelsRoot:   n.ModelsRoot,
			network:      func() proto.NetworkConfig { return n.shared.network(n.serverURL) },
			modelLogins:  n.shared.modelLogins,
			registries:   func() *registryprobe.Prober { return n.shared.registries },
			storage:      n.storageWork,
			emit:         func(t string, d any) { n.link.emit(n.log, n.logWork(), t, d) },
			progress:     n.link.gate,
			captureEpoch: n.link.captureObservationConnection,
			phaseReporter: func(enabled bool, id, transport string) func(string) {
				return n.link.peerTransferPhaseReporter(n.log, enabled, id, transport)
			},
		})
	})
	return &n.models
}

func (m *nodeModels) wire(deps modelDeps) {
	m.deps = deps
	m.dlMu.Lock()
	if m.downloading == nil {
		m.downloading = map[string]*modelDownload{}
	}
	m.dlMu.Unlock()
	m.syncMu.Lock()
	if m.modelSyncs == nil {
		m.modelSyncs = map[string]*activeModelSync{}
	}
	m.syncMu.Unlock()
}

var modelHandlers = map[string]func(*nodeModels, context.Context, json.RawMessage) (any, error){
	proto.RPCModelDownloadStop: (*nodeModels).rpcModelDownloadStop,
	proto.RPCModelCopyStop:     (*nodeModels).rpcModelCopyStop,
	proto.RPCModelEvict:        (*nodeModels).rpcModelEvict,
	proto.RPCCacheEvict:        (*nodeModels).rpcCacheEvict,
	proto.RPCModelInspectDir:   (*nodeModels).rpcInspectModelDir,
	proto.RPCSourceProbe:       (*nodeModels).rpcSourceProbe,
	proto.RPCModelSyncListen:   (*nodeModels).rpcModelSyncListen,
	proto.RPCModelSyncSend:     (*nodeModels).rpcModelSyncSend,
	proto.RPCModelSyncStop:     (*nodeModels).rpcModelSyncStop,
	proto.RPCModelSyncProbe:    (*nodeModels).rpcModelSyncProbe,
}

func (m *nodeModels) handler(method string) func(context.Context, json.RawMessage) (any, error) {
	if handle := modelHandlers[method]; handle != nil {
		return func(ctx context.Context, raw json.RawMessage) (any, error) { return handle(m, ctx, raw) }
	}
	return nil
}

func (m *nodeModels) resolveModelPath(target string) string {
	if filepath.IsAbs(target) {
		return target
	}
	return filepath.Join(m.deps.modelsRoot(), target)
}

func (m *nodeModels) storageRoot(task proto.ModelFileTask) (string, bool, error) {
	s := m.deps.storage()
	if task.StorageID == 0 || s == nil {
		return m.deps.modelsRoot(), true, nil
	}
	return s.root(task)
}

func (m *nodeModels) storageRoots() []string {
	return append([]string{filepath.Clean(m.deps.modelsRoot())}, m.deps.storage().roots()...)
}

func (m *nodeModels) waitForStorage(task proto.ModelFileTask, retry bool) {
	if m.deps.storage().park(task, false, retry) {
		m.deps.storage().poke(false)
	}
}

func (m *nodeModels) dropWaitingUnder(target string) {
	s := m.deps.storage()
	if s == nil {
		return
	}
	for _, task := range s.allParked() {
		root, _, err := m.storageRoot(task)
		if err != nil {
			continue
		}
		abs, err := resolveStorageTarget(root, taskTarget(task))
		if err == nil && (pathWithin(target, abs) || pathWithin(abs, target)) {
			s.dropTask(task)
		}
	}
}

func (m *nodeModels) pruneWaiting(desired []proto.ModelFileTask) {
	listed := make(map[string]bool, len(desired))
	for _, task := range desired {
		listed[task.Key] = true
	}
	m.dlMu.Lock()
	for key := range m.stoppedCopies {
		if !listed[key] {
			delete(m.stoppedCopies, key)
		}
	}
	for key, active := range m.downloading {
		if active.copy && !listed[key] {
			active.cancel()
		}
	}
	m.dlMu.Unlock()
	m.deps.storage().pruneParked(listed)
}

// reportModelFile reports model transfer progress/status through the node's progress gate.
func (m *nodeModels) reportModelFile(st proto.ModelFileStatus) {
	m.reportModelFileContext(context.Background(), st)
}

func (m *nodeModels) reportModelFileContext(ctx context.Context, st proto.ModelFileStatus) {
	terminal := proto.ModelFileStateReady(st.State) ||
		st.State == proto.MFFailed || st.State == proto.MFAbsent || st.State == proto.MFInsufficientDisk
	milestone := st.State
	if st.Preparation != nil {
		milestone += "\x00" + st.Preparation.Attempt + "\x00" + st.Preparation.Phase + fmt.Sprint(st.Preparation.Stalled)
	}
	epoch := m.deps.captureEpoch()
	m.deps.progress().report(modelFileProgressKey(st.Key), milestone, terminal, func() {
		if ctx.Err() != nil || (st.Acquisition == proto.ModelAcquireCopy && epoch != m.deps.captureEpoch()) {
			return
		}
		m.deps.emit(proto.TStatusModelFile, st)
	})
}

func (m *nodeModels) refuseModelFiles(tasks []proto.ModelFileTask) {
	for _, mf := range tasks {
		m.failModelFile(mf, hostsim.ErrRefused)
	}
}

func (m *nodeModels) hasDownloadUnder(dir string) bool {
	m.dlMu.Lock()
	defer m.dlMu.Unlock()
	for _, transfer := range m.downloading {
		if transfer.target != "" && pathWithin(dir, filepath.Clean(transfer.target)) {
			return true
		}
	}
	return false
}

func (m *nodeModels) hasSyncUnder(dir string) bool {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	for _, sync := range m.modelSyncs {
		if sync.target != "" && pathWithin(dir, filepath.Clean(sync.target)) {
			return true
		}
	}
	return false
}

// attachRelay attaches a peer relay stream to a live model sync receiver.
func (m *nodeModels) attachRelay(transferID string) (*agentmodelsync.Receiver, func()) {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	for _, active := range m.modelSyncs {
		if active.transferID == transferID && !active.canceled.Load() && active.relayDone == nil && active.receiver != nil {
			done := make(chan struct{})
			active.relayDone = done
			release := func() { m.syncMu.Lock(); active.relayDone = nil; close(done); m.syncMu.Unlock() }
			return active.receiver, release
		}
	}
	return nil, nil
}

// relayAttached returns the channel closed when the relay stream detaches.
func (m *nodeModels) relayAttached(transferID string) <-chan struct{} {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	for _, active := range m.modelSyncs {
		if active.transferID == transferID {
			return active.relayDone
		}
	}
	return nil
}
