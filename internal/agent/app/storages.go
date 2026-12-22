package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/engine"
	"gpuworks.ai/gpuworks/internal/agent/modelscan"
	"gpuworks.ai/gpuworks/internal/agent/storagemount"
	"gpuworks.ai/gpuworks/internal/proto"
)

// storageHealthInterval is how often the agent re-checks its storages. The
// check is local (mountinfo plus a time-limited statfs); only a change is
// reported to the server.
const storageHealthInterval = 30 * time.Second

// storageMountTimeout bounds one mount or umount command.
const storageMountTimeout = 20 * time.Second

// errStorageReadOnly is why a write task for a storage that is ready but
// read-only here fails instead of waiting: waiting would never end.
var errStorageReadOnly = errors.New("storage is read-only on this node")

// storageRuntime keeps the storages the server wants usable on this node and
// their last state. A storage is made usable in the background, so a slow or
// hanging NFS mount never holds up the control connection.
type storageRuntime struct {
	log      *slog.Logger
	stateDir string
	manager  *storagemount.Manager
	eviction storageModelEviction
	// timeouts bound the calls into a share (storageDo); a test shortens its
	// own runtime's.
	timeouts storageTimeouts
	// scans continues a storage scan from the page before it, so a page does
	// not walk again what the earlier pages covered.
	scans modelscan.Pager
	// users answer whether something on the node works under a directory,
	// and reads are the directories a peer transfer is reading a model from
	// right now: together, what keeps a hung mount from being forced off
	// (storage_in_use.go).
	users []func(dir string) bool
	reads pathUses
	// gates are the mount points a remount closes to new users
	// (storages_remount.go).
	gates mountGates

	mu        sync.RWMutex
	tasks     map[uint]proto.StorageTask
	known     bool // the server sent a storage list at least once
	statuses  map[uint]storagemount.Status
	reported  []proto.StorageStatus
	heartbeat map[uint]time.Time
	// hbInvalid remembers the storages whose heartbeat the server asked for
	// without an interval, so the protocol error is logged once.
	hbInvalid map[uint]bool
	// waiting holds model-file tasks for storages that were not ready yet;
	// they are retried after every check. A task leaves it when it runs, is
	// withdrawn or evicted, or when its storage is removed. Like writerWaiting
	// it keeps one task per key: a newer task for the key replaces the parked
	// one (see modelfile_queue.go).
	waiting map[string]proto.ModelFileTask
	// writerWaiting holds tasks blocked by another writer or the copy limit.
	// Owner return retries them directly; non-zero storages are checked again.
	// A key is parked in at most one of the two queues.
	writerWaiting map[string]proto.ModelFileTask
	// incomingSwept holds the storages whose leftover upload staging this
	// process already swept once (sweepIncomingOnce).
	incomingSwept map[uint]bool

	trigger chan bool // true forces a status report
}

// runner and nodeRoot are set together, for an agent that mounts on its node
// from a pod (storagemount.Options.NodeRoot).
func newStorageRuntime(log *slog.Logger, stateDir string, busy func(string) bool, users []func(dir string) bool, runner storagemount.Runner, nodeRoot string, eviction storageModelEviction) *storageRuntime {
	s := &storageRuntime{
		log: log, stateDir: stateDir, timeouts: defaultStorageTimeouts(), users: users,
		tasks: map[uint]proto.StorageTask{}, statuses: map[uint]storagemount.Status{},
		heartbeat: map[uint]time.Time{}, hbInvalid: map[uint]bool{}, waiting: map[string]proto.ModelFileTask{},
		writerWaiting: map[string]proto.ModelFileTask{}, incomingSwept: map[uint]bool{}, trigger: make(chan bool, 1),
	}
	eviction.storage, eviction.stateDir = s, stateDir
	s.eviction = eviction
	s.manager = storagemount.New(storagemount.Options{
		StateFile: filepath.Join(stateDir, "storage-mounts.json"),
		// A probe answers through a control RPC with a time limit of its
		// own; a mount that is still trying after 20 seconds is reported
		// as an unreachable server inside that limit instead of a bare
		// timeout.
		MountTimeout: storageMountTimeout,
		ProbeDir:     filepath.Join(stateDir, "probe-mounts"),
		Busy:         busy,
		InUse:        s.inUse,
		Runner:       runner,
		NodeRoot:     nodeRoot,
	})
	return s
}

// storageWork is the node's storage owner (ADR 0066): the storages it
// mounts, their last state, and the model-file tasks waiting for one. Nil
// only on a node a test builds without it. The methods NodeRuntime calls
// straight through answer for nil: apply, do, roots, readyMount, pathUsage,
// limits, holdRead, enter, the model-file queue, and handler with every RPC
// it returns. The rest run only where the caller checked first: check, poke
// and the heartbeat and upload sweeps under runStorages, root under
// storageRoot, poke under waitForStorage once park took the task, and inUse
// from the mount manager this owner built.
func (n *NodeRuntime) storageWork() *storageRuntime { return n.storage }

// mountBusy reports whether a running instance mounts something under path,
// so a storage is never unmounted from under a live container.
func mountBusy(eng func() *engine.Engine) func(string) bool {
	return func(path string) bool {
		e := eng()
		if e == nil {
			return false
		}
		clean := filepath.Clean(path)
		for _, spec := range e.RunningSpecs() {
			if spec.ModelPath != "" && pathWithin(clean, filepath.Clean(spec.ModelPath)) {
				return true
			}
			for _, mount := range spec.Mounts {
				if mount.Source != "" && pathWithin(clean, filepath.Clean(mount.Source)) {
					return true
				}
			}
		}
		return false
	}
}

func (s *storageRuntime) apply(tasks []proto.StorageTask) {
	if tasks == nil || s == nil {
		return
	}
	s.mu.Lock()
	s.known = true
	previous := s.tasks
	s.tasks = make(map[uint]proto.StorageTask, len(tasks))
	for _, task := range tasks {
		s.tasks[task.ID] = task
	}
	// A storage removed or defined anew is no longer the tree a scan of it
	// was walking: the next page of that scan starts from the root.
	for id, old := range previous {
		if next, ok := s.tasks[id]; !ok || storageSpec(next) != storageSpec(old) {
			s.scans.Drop(old.Path)
		}
	}
	// A storage the server no longer lists takes its parked tasks with it:
	// they would otherwise start writing the day the id comes back.
	for key, task := range s.waiting {
		if _, ok := s.tasks[task.StorageID]; !ok && task.StorageID != 0 {
			delete(s.waiting, key)
		}
	}
	for key, task := range s.writerWaiting {
		if _, ok := s.tasks[task.StorageID]; !ok && task.StorageID != 0 {
			delete(s.writerWaiting, key)
		}
	}
	for id := range s.hbInvalid {
		if _, ok := s.tasks[id]; !ok {
			delete(s.hbInvalid, id)
		}
	}
	s.mu.Unlock()
	s.poke(true)
}

// poke asks the background loop for a check now; force makes it report even
// when nothing changed. A poke while one is pending is dropped.
func (s *storageRuntime) poke(force bool) {
	select {
	case s.trigger <- force:
	default:
	}
}

// run is the background loop: check on every trigger and every
// storageHealthInterval, report changes, keep heartbeats fresh and retry the
// model-file tasks that were waiting for a storage.
func (s *storageRuntime) run(ctx context.Context, emit func(string, any), retry func(context.Context, proto.ModelFileTask)) {
	if s == nil {
		return
	}
	ticker := time.NewTicker(storageHealthInterval)
	defer ticker.Stop()
	for {
		force := false
		select {
		case <-ctx.Done():
			return
		case force = <-s.pokes():
		case <-ticker.C:
		}
		s.checkAndDispatch(ctx, force, emit, retry)
	}
}

// pokes is where the background loop hears a poke.
func (s *storageRuntime) pokes() <-chan bool { return s.trigger }

func (s *storageRuntime) checkAndDispatch(ctx context.Context, force bool, emit func(string, any), retry func(context.Context, proto.ModelFileTask)) {
	if s == nil {
		return
	}
	report, changed, waiting, known := s.check(ctx, force)
	if !known {
		return
	}
	if changed {
		emit(proto.TStatusStorage, proto.StorageStatusReport{Storages: report})
	}
	s.refreshHeartbeats()
	s.sweepIncomingOnce()
	for _, task := range waiting {
		retry(ctx, task)
	}
}

// check reconciles every storage the server listed, records the result, and
// returns the report with whether it is to be sent, and the model-file tasks
// whose storage is ready now. known is false until the server has sent a
// storage list, and nothing is checked before.
func (s *storageRuntime) check(ctx context.Context, force bool) (report []proto.StorageStatus, changed bool, waiting []proto.ModelFileTask, known bool) {
	s.mu.RLock()
	known = s.known
	specs := make([]storagemount.Spec, 0, len(s.tasks))
	for _, task := range s.tasks {
		specs = append(specs, storageSpec(task))
	}
	s.mu.RUnlock()
	if !known {
		return nil, false, nil, false
	}
	statuses := s.manager.Reconcile(ctx, specs)
	s.mu.Lock()
	s.statuses = make(map[uint]storagemount.Status, len(statuses))
	for _, st := range statuses {
		s.statuses[st.ID] = st
		if st.State != storagemount.StateReady {
			// Unmounted or failing: what a scan listed there may not be
			// what comes back.
			s.scans.Drop(st.Path)
		}
	}
	report = make([]proto.StorageStatus, 0, len(statuses))
	for _, st := range statuses {
		report = append(report, storageStatusReport(st))
	}
	changed = force || storageReportChanged(s.reported, report)
	if changed {
		s.reported = report
	}
	waiting = make([]proto.ModelFileTask, 0, len(s.waiting))
	for _, task := range s.waiting {
		if st, ok := s.statuses[task.StorageID]; ok && st.State == storagemount.StateReady {
			// The retry removes or re-parks the task. Until then it stays queued
			// so that eviction or a newer task for the key can fence this
			// snapshot (see retryParkedModelFile).
			waiting = append(waiting, task)
		}
	}
	s.mu.Unlock()
	return report, changed, waiting, true
}

// storageStatusReport is what the server is told of one storage.
func storageStatusReport(st storagemount.Status) proto.StorageStatus {
	return proto.StorageStatus{
		ID: st.ID, State: st.State, Reason: st.Reason, Message: st.Message, Path: st.Path, Writable: st.Writable,
		TotalBytes: st.TotalBytes, AvailableBytes: st.AvailableBytes, CachePath: st.CachePath,
		CacheTotalBytes: st.CacheTotalBytes, CacheAvailableBytes: st.CacheAvailableBytes,
		SharedFSType: st.SharedFSType, SharedFSSource: st.SharedFSSource, MountOptions: st.MountOptions,
	}
}

// storageReportChanged ignores capacity drift under 1% so a busy disk does not
// turn into a report every check.
func storageReportChanged(prev, next []proto.StorageStatus) bool {
	if len(prev) != len(next) {
		return true
	}
	byID := make(map[uint]proto.StorageStatus, len(prev))
	for _, st := range prev {
		byID[st.ID] = st
	}
	moved := func(a, b, total int64) bool {
		d := a - b
		if d < 0 {
			d = -d
		}
		return total > 0 && d*100 > total
	}
	for _, st := range next {
		old, ok := byID[st.ID]
		if !ok || old.State != st.State || old.Reason != st.Reason || old.Message != st.Message ||
			old.Path != st.Path || old.Writable != st.Writable || old.CachePath != st.CachePath ||
			old.SharedFSType != st.SharedFSType || old.SharedFSSource != st.SharedFSSource || old.MountOptions != st.MountOptions ||
			moved(old.AvailableBytes, st.AvailableBytes, st.TotalBytes) || moved(old.TotalBytes, st.TotalBytes, st.TotalBytes) ||
			moved(old.CacheAvailableBytes, st.CacheAvailableBytes, st.CacheTotalBytes) {
			return true
		}
	}
	return false
}

// storageSpec turns a server task into the mount manager's spec. The server
// always sends explicit directories (merged with the node's overrides), so
// there are no agent-side defaults: a missing one makes the storage fail with
// path_missing in the mount manager.
func storageSpec(task proto.StorageTask) storagemount.Spec {
	return storagemount.Spec{ID: task.ID, Name: task.Name, Type: task.Type, Path: task.Path,
		Export: task.Export, MountOptions: task.MountOptions, Existing: task.Existing, CachePath: task.CachePath}
}

// root is the directory a model-file task's RelPath is relative to on one of
// the configured storages, and whether the storage is usable for it now. A
// storage that is ready but read-only here can never take the write, which is
// an error rather than a wait.
func (s *storageRuntime) root(task proto.ModelFileTask) (string, bool, error) {
	s.mu.RLock()
	storageTask, ok := s.tasks[task.StorageID]
	status, checked := s.statuses[task.StorageID]
	s.mu.RUnlock()
	if !ok {
		return "", false, fmt.Errorf("storage %d is not configured on this node", task.StorageID)
	}
	spec := storageSpec(storageTask)
	switch {
	case spec.Type == proto.StorageLocal:
		if strings.TrimSpace(spec.Path) == "" {
			return "", false, fmt.Errorf("storage %s has no directory on this node", spec.Name)
		}
		return spec.Path, true, nil
	case task.Cache:
		if strings.TrimSpace(spec.CachePath) == "" {
			return "", false, fmt.Errorf("storage %s has no cache directory on this node", spec.Name)
		}
		return spec.CachePath, checked && status.State == storagemount.StateReady, nil
	default:
		if !checked || status.State != storagemount.StateReady {
			return spec.Path, false, nil
		}
		if !status.Writable {
			return "", false, errStorageReadOnly
		}
		return spec.Path, true, nil
	}
}

// do runs a filesystem access under a storage through the mount manager's
// guard: bounded by timeout, and at most one call in flight per (storage, op),
// so a hung NFS mount costs one blocked goroutine rather than one per caller.
// Without storage support fn runs unguarded.
func (s *storageRuntime) do(storageID uint, op string, timeout time.Duration, fn func() error) error {
	if s == nil {
		return fn()
	}
	return s.manager.Do(storageID, op, timeout, fn)
}

// pruneParked drops the parked tasks whose key is not listed.
func (s *storageRuntime) pruneParked(listed map[string]bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.waiting {
		if !listed[key] {
			delete(s.waiting, key)
		}
	}
	for key := range s.writerWaiting {
		if !listed[key] {
			delete(s.writerWaiting, key)
		}
	}
}

// roots lists local storage roots and node cache directories (without the
// models root).
func (s *storageRuntime) roots() []string {
	if s == nil {
		return nil
	}
	var roots []string
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, task := range s.tasks {
		spec := storageSpec(task)
		if spec.Type == proto.StorageLocal && spec.Path != "" {
			roots = append(roots, filepath.Clean(spec.Path))
		}
		if spec.Type == proto.StorageNFSCache && spec.CachePath != "" {
			roots = append(roots, filepath.Clean(spec.CachePath))
		}
	}
	return roots
}

// readyMount is a shared storage's mount point when it is ready here.
func (s *storageRuntime) readyMount(storageID uint) (string, storagemount.Status, error) {
	if s == nil {
		return "", storagemount.Status{}, errStoragesUnavailable
	}
	s.mu.RLock()
	task, ok := s.tasks[storageID]
	status, checked := s.statuses[storageID]
	s.mu.RUnlock()
	if !ok {
		return "", status, fmt.Errorf("storage %d is not configured on this node", storageID)
	}
	if !proto.StorageShared(task.Type) {
		return "", status, fmt.Errorf("storage %s is not shared", task.Name)
	}
	if !checked || status.State != storagemount.StateReady {
		return "", status, fmt.Errorf("storage %s is not ready on this node (%s)", task.Name, status.State)
	}
	if !s.backed(storageSpec(task)) {
		return "", status, fmt.Errorf("storage %s is not mounted on this node any more", task.Name)
	}
	return storageSpec(task).Path, status, nil
}

// pathUsage reports the last known capacity of each storage on this node
// without touching the filesystems again (a hung NFS mount must not stall the
// node status report).
func (s *storageRuntime) pathUsage() []proto.PathUsage {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []proto.PathUsage
	for id, st := range s.statuses {
		if st.State != storagemount.StateReady {
			continue
		}
		if st.TotalBytes > 0 {
			out = append(out, proto.PathUsage{Kind: proto.PathKindStorage, StorageID: id, Path: st.Path, TotalBytes: st.TotalBytes, AvailableBytes: st.AvailableBytes})
		}
		if st.CacheTotalBytes > 0 {
			out = append(out, proto.PathUsage{Kind: proto.PathKindStorageCache, StorageID: id, Path: st.CachePath, TotalBytes: st.CacheTotalBytes, AvailableBytes: st.CacheAvailableBytes})
		}
	}
	return out
}

// standardRootStateDir mirrors cmd/gpuworks-agent's defaultStateDir system
// path: the one root layout whose <state>/models is the default storage
// directory (/opt/gpuworks/models) already, so offering a directory there
// would state the same fact twice.
const standardRootStateDir = "/opt/gpuworks"

// OwnModelsDir is the directory the agent offers the server for its model
// files (see proto.Hello.OwnModelsDir). An agent without root cannot write
// the storages' own directories and always offers <state>/models. A root
// agent at the standard layout keeps using the storages' directories, which
// are <state>/models there; a root agent with any other state directory - a
// cloud install on a data disk, a CI container - offers its directory too,
// so the first desired state cannot silently relocate its models to the
// global default. The server records the offer once and never replaces a
// directory an operator set.
func (n *NodeRuntime) OwnModelsDir() string {
	return ownModelsDir(n.stateDir, os.Geteuid())
}

func ownModelsDir(stateDir string, euid int) string {
	if euid == 0 && filepath.Clean(stateDir) == standardRootStateDir {
		return ""
	}
	return filepath.Join(stateDir, "models")
}

// storageTimeouts are the time limits of the agent's calls into a share. A
// call that outlives its limit is left behind (a hung NFS mount cannot be
// interrupted) and its storage refuses a second one of the same kind until it
// returns.
type storageTimeouts struct {
	marker    time.Duration // reading a model's completion marker and checking its files
	space     time.Duration // one free-space check
	heartbeat time.Duration // writing this control plane's heartbeat
	sweep     time.Duration // emptying the storage's trash
	peers     time.Duration // reading the other control planes' heartbeats
	remove    time.Duration // removing a model directory
	scanGrace time.Duration // how long a scan page may overrun its deadline
}

func defaultStorageTimeouts() storageTimeouts {
	return storageTimeouts{
		marker: 30 * time.Second, space: 30 * time.Second, heartbeat: 30 * time.Second,
		sweep: 5 * time.Minute, peers: 15 * time.Second, remove: 30 * time.Second, scanGrace: 10 * time.Second,
	}
}

// limits returns the runtime's timeouts, or defaults when storage support is absent.
func (s *storageRuntime) limits() storageTimeouts {
	if s == nil {
		return defaultStorageTimeouts()
	}
	return s.timeouts
}
