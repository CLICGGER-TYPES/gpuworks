package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Collection bounds.
const (
	DefaultBundleWindow = time.Hour
	MaxBundleWindow     = 7 * 24 * time.Hour
	// SuggestedScopeWindow is how far back the default scope suggestion looks
	// for failed deployments and recently active nodes.
	SuggestedScopeWindow = 24 * time.Hour
	// BundleKeep is how long a finished collection stays for download.
	BundleKeep = 7 * 24 * time.Hour
	// MaxBundleInstances bounds the instances whose logs one collection
	// reads; MaxBundleNodes the nodes it asks.
	MaxBundleInstances = 64
	MaxBundleNodes     = 64
	// InstanceLogBytes and ServerLogBytes bound one instance's and the
	// server's log in a collection.
	InstanceLogBytes = int64(64 << 20)
	ServerLogBytes   = int64(256 << 20)
)

// Sources are the installation's records a collection reads (app wires them).
type Sources interface {
	// OpenNodeFiles opens a node's part: the agent log and the named debug
	// session files, as a tar (diagnostics.read).
	OpenNodeFiles(ctx context.Context, uuid string, sessions []string) (io.ReadCloser, error)
	// InstanceLogs writes an instance's stored log lines in the window,
	// oldest first, up to max bytes; truncated says it stopped there.
	InstanceLogs(ctx context.Context, uuid string, from, to time.Time, w io.Writer, max int64) (truncated bool, err error)
	// InstanceNodes are the nodes the instances are on.
	InstanceNodes(uuids []string) ([]string, error)
	// DeploymentInstances are the deployments' instances.
	DeploymentInstances(ids []uint) ([]string, error)
	// DeploymentStartup is what the records say of a deployment's startup.
	DeploymentStartup(id uint) (StartupRecords, error)
	// EventInstances are the instances the deployment's events in the window
	// name, the latest first and at most limit: the ones removed since too.
	EventInstances(id uint, from, to time.Time, limit int) ([]StartupInstance, error)
	// SuggestScope recommends deployments and nodes to collect based on recent
	// failures and active deployments since the given time.
	SuggestScope(ctx context.Context, since time.Time, maxDeployments, maxNodes int) (SuggestedScope, error)
	// Snapshot is the related records, by document name.
	Snapshot(ctx context.Context, scope SnapshotScope) (map[string]any, error)
	// ServerLogFiles are the server's log file and its rotated generations.
	ServerLogFiles() []string
	// ServerDirs are the directories whose filesystems server/disk.json
	// reports.
	ServerDirs() []ServerDir
	// Version is the server's version.
	Version() string
}

// SnapshotScope is what a collection's records cover.
type SnapshotScope struct {
	From, To      time.Time
	DeploymentIDs []uint
	InstanceUUIDs []string
	NodeUUIDs     []string
}

// SuggestedScope is the server's recommended starting selection for a new
// diagnostics collection.
type SuggestedScope struct {
	WindowSeconds       int
	DeploymentIDs       []uint
	FailedDeploymentIDs []uint
	NodeUUIDs           []string
}

// BundleRequest starts a collection. A zero window is the last hour.
type BundleRequest struct {
	From, To      time.Time
	DeploymentIDs []uint
	InstanceUUIDs []string
	NodeUUIDs     []string
	RequestedBy   string
	// Startup chooses the window and the nodes left out, and the instances,
	// so that the collection covers the deployments since their startup
	// (coverStartup).
	Startup bool
	// Doctor runs each collected node's diagnosis (up to two minutes).
	Doctor bool
}

// Bundle is a collection as it stands; it is also the collection's
// manifest.json.
type Bundle struct {
	ID          string     `json:"id"`
	RequestedBy string     `json:"requested_by"`
	CreatedAt   time.Time  `json:"created_at"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
	From        time.Time  `json:"from"`
	To          time.Time  `json:"to"`
	Deployments []uint     `json:"deployment_ids"`
	Instances   []string   `json:"instance_uuids"`
	Nodes       []string   `json:"node_uuids"`
	Doctor      bool       `json:"doctor"`
	Version     string     `json:"server_version"`
	State       string     `json:"state"` // running, ready, failed
	// Code says why a failed collection failed, when that is known
	// (messages.ErrorDiagnosticsCollection*); Error is then its English
	// fallback. Empty for any other failure, and in manifests written
	// before it.
	Code      string             `json:"code,omitempty"`
	Params    *BundleErrorParams `json:"params,omitempty"`
	Error     string             `json:"error,omitempty"`
	SizeBytes int64              `json:"size_bytes"`
	Items     []BundleItem       `json:"items"`
}

// BundleItem is one part of a collection, reported as a check (ADR 0067):
// pass (collected whole), warn (collected up to its size bound), skip (not
// read: the node is offline or its agent predates the read) or fail. Status
// is one of proto.Check*; Code (package messages) says why for every status
// but pass; Evidence is the error text of the read that failed, kept apart
// from the message. The manifest on disk and in the archive is this shape;
// manifests written before it are read by UnmarshalJSON.
type BundleItem struct {
	// Path is where the part is (or would be) in the archive.
	Path     string `json:"path"`
	Status   string `json:"status"`
	Code     string `json:"code,omitempty"`
	Evidence string `json:"evidence,omitempty"`
	Bytes    int64  `json:"bytes"`
}

// BundleDir is where collections are kept.
func (m *Manager) BundleDir() string {
	if m.bundleDir != "" {
		return m.bundleDir
	}
	return filepath.Join(m.dir, "bundles")
}

// StallReportDir is where a server whose data directory is dataDir keeps
// its stall reports (internal/stallwatch): beside the collections, so a
// collection can take the ones in its window.
func StallReportDir(dataDir string) string {
	return filepath.Join(dataDir, "diagnostics", "stalls")
}

// stallDir is StallReportDir as this manager sees it.
func (m *Manager) stallDir() string { return filepath.Join(m.dir, "stalls") }

// SetBundleDir puts collections somewhere other than the data directory:
// the offline command builds next to its output, so it still works when
// the data directory's disk is the one that is full.
func (m *Manager) SetBundleDir(dir string) { m.bundleDir = dir }

// SetSources wires what collections read; until then they are unavailable.
func (m *Manager) SetSources(s Sources) { m.sources = s }

// StartBundle begins a collection in the background; one runs at a time.
// It runs within the leadership term RunTerm holds, not the request that
// asked for it: the term's end stops it and it fails with
// DIAGNOSTICS_COLLECTION_TERM_ENDED (bundle_term.go); between terms it is
// refused with that code.
func (m *Manager) StartBundle(_ context.Context, req BundleRequest) (Bundle, error) {
	if !m.inTerm() {
		return Bundle{}, errCollectionTermEnded()
	}
	run, err := m.beginBundle(req, true)
	if err != nil {
		return Bundle{}, err
	}
	go func() {
		defer func() {
			if run.cancel != nil {
				run.cancel()
			}
			close(run.done)
		}()
		built, err := m.buildBundle(run.ctx, run.begun)
		m.finishBundle(run, built, run.outcome(err))
	}()
	return run.begun, nil
}

// CollectNow builds a collection in the caller's goroutine and answers it
// with its archive's path: the command line's way, for a server that is not
// running.
func (m *Manager) CollectNow(ctx context.Context, req BundleRequest) (Bundle, string, error) {
	run, err := m.beginBundle(req, false)
	if err != nil {
		return Bundle{}, "", err
	}
	defer close(run.done)
	built, err := m.buildBundle(ctx, run.begun)
	m.finishBundle(run, built, err)
	done, _ := m.Bundle(run.begun.ID)
	if err != nil {
		return done, "", err
	}
	return done, m.bundleArchive(run.begun.ID), nil
}

// ValidWindow reports a window a collection, or a member's part of one, can
// be made for.
func ValidWindow(from, to time.Time) bool {
	return from.Before(to) && to.Sub(from) <= MaxBundleWindow
}

// beginBundle checks a request and records the collection as running;
// inTerm binds it to the term RunTerm holds (StartBundle), refused when the
// term ended meanwhile.
func (m *Manager) beginBundle(req BundleRequest, inTerm bool) (*runningBundle, error) {
	if m.sources == nil {
		return nil, fmt.Errorf("diagnostics collection is not available")
	}
	if id, unknown := m.scope.UnknownDeployment(req.DeploymentIDs); unknown {
		return nil, messages.NewProductError(messages.ErrorDiagnosticsScopeUnknown, "no such deployment", map[string]any{"id": fmt.Sprint(id)})
	}
	if uuid, unknown := m.scope.UnknownNode(req.NodeUUIDs); unknown {
		return nil, messages.NewProductError(messages.ErrorDiagnosticsScopeUnknown, "no such node", map[string]any{"id": uuid})
	}
	now := m.now()
	if req.Startup {
		var err error
		if req, err = m.coverStartup(req, now); err != nil {
			return nil, err
		}
	}
	if req.To.IsZero() {
		req.To = now
	}
	if req.From.IsZero() {
		req.From = req.To.Add(-DefaultBundleWindow)
	}
	if !ValidWindow(req.From, req.To) {
		return nil, messages.NewProductError(messages.ErrorDiagnosticsBundleInvalid, "the window must end after it starts and span at most 7 days",
			map[string]any{"field": "window", "max": int(MaxBundleWindow.Seconds())})
	}
	instances := append([]string(nil), req.InstanceUUIDs...)
	var historicalNodes []string
	if len(req.DeploymentIDs) > 0 && !req.Startup {
		more, err := m.sources.DeploymentInstances(req.DeploymentIDs)
		if err != nil {
			return nil, err
		}
		instances = append(instances, more...)
		instances = sortedUnique(instances)
		// Include removed instances named by events in the window (such as
		// failed/rebuilt replicas whose container logs outlive the instance
		// row), while keeping present instances first and respecting bounds.
		present := make(map[string]bool, len(instances))
		for _, u := range instances {
			present[u] = true
		}
		for _, id := range req.DeploymentIDs {
			named, err := m.sources.EventInstances(id, req.From, req.To, MaxBundleInstances)
			if err != nil {
				return nil, err
			}
			added := 0
			for _, inst := range named {
				if inst.NodeUUID != "" {
					historicalNodes = append(historicalNodes, inst.NodeUUID)
				}
				if inst.UUID == "" || present[inst.UUID] {
					continue
				}
				if added >= maxRemovedInstances || len(instances) >= MaxBundleInstances {
					break
				}
				present[inst.UUID] = true
				instances = append(instances, inst.UUID)
				added++
			}
		}
	}
	instances = sortedUnique(instances)
	nodes := sortedUnique(req.NodeUUIDs)
	if len(nodes) == 0 {
		// No node named: the nodes the chosen instances (including removed
		// historical ones from the window) are or were on.
		var running []string
		if len(instances) > 0 {
			var err error
			running, err = m.sources.InstanceNodes(instances)
			if err != nil {
				return nil, err
			}
		}
		nodes = sortedUnique(append(running, historicalNodes...))
		if len(nodes) > MaxBundleNodes {
			nodes = nodes[:MaxBundleNodes]
		}
	}
	if len(instances) > MaxBundleInstances || len(nodes) > MaxBundleNodes {
		return nil, messages.NewProductError(messages.ErrorDiagnosticsBundleInvalid, "a collection reads at most 64 instances and 64 nodes",
			map[string]any{"field": "scope", "max": MaxBundleNodes})
	}

	m.mu.Lock()
	if m.bundle != nil {
		id := m.bundle.begun.ID
		m.mu.Unlock()
		return nil, messages.NewProductError(messages.ErrorDiagnosticsBundleRunning, "a diagnostics collection is already running", map[string]any{"bundle": id})
	}
	run := &runningBundle{done: make(chan struct{}), written: make(chan struct{})}
	if inTerm {
		if m.term == nil {
			m.mu.Unlock()
			return nil, errCollectionTermEnded()
		}
		run.ctx, run.cancel = context.WithCancel(m.term)
	}
	b := Bundle{ID: now.UTC().Format("20060102-150405") + "-" + auth.NewUUID()[:8], RequestedBy: req.RequestedBy, CreatedAt: now,
		From: req.From, To: req.To, Deployments: append([]uint{}, req.DeploymentIDs...), Instances: instances, Nodes: nodes,
		Doctor: req.Doctor, Version: m.sources.Version(), State: "running", Items: []BundleItem{}}
	run.begun = b
	m.bundle = run
	m.mu.Unlock()

	if err := m.mkdirAll(m.BundleDir(), 0o700); err != nil {
		if run.cancel != nil {
			run.cancel()
		}
		b.Items = stageFailedItems(b, err)
		classified := m.classifyBundleError(err)
		m.finishBundle(run, b, classified)
		close(run.done)
		return nil, classified
	}
	sweepBundles(m.BundleDir(), BundleKeep, now)
	m.writeBundleManifest(b)
	m.log.Warn("diagnostics collection started", "bundle", b.ID, "by", req.RequestedBy, "from", req.From.UTC().Format(time.RFC3339),
		"to", req.To.UTC().Format(time.RFC3339), "deployments", fmt.Sprint(req.DeploymentIDs), "instances", len(instances), "nodes", len(nodes))
	return run, nil
}

// finishBundle writes run's outcome once: the build's own, or the term's
// end when the build did not stop within the final-write limit
// (stopBundle). An outcome that comes second is dropped, and the archive a
// late build packed with it. The slot is freed before the outcome is
// written, so a caller that reads the collection ended can start the next
// one at once (GWKS-1073); the collection stays owned here until its
// manifest is written, so a reader that finds it running and unowned reads
// it again to the outcome (Bundle), and a term that ends meanwhile waits for
// that write (RunTerm), so the manifest a later start reads is the outcome
// rather than running.
func (m *Manager) finishBundle(run *runningBundle, b Bundle, err error) {
	m.mu.Lock()
	second := run.finished
	if !second {
		run.finished, run.kept = true, err == nil
		if m.bundle == run {
			m.bundle = nil
		}
		if m.finishing == nil {
			m.finishing = map[string]*runningBundle{}
		}
		m.finishing[b.ID] = run
	}
	kept := run.kept
	hook := m.outcomeHook
	m.mu.Unlock()
	if second {
		if !kept {
			_ = os.Remove(m.bundleArchive(b.ID))
		}
		m.log.Warn("diagnostics collection outcome dropped: the collection had already ended", "bundle", b.ID, "err", err)
		return
	}
	finished := m.now()
	b.FinishedAt = &finished
	b.State = "ready"
	if err != nil {
		b.State, b.Error = "failed", err.Error()
		var pe *messages.ProductError
		if errors.As(err, &pe) {
			b.Code = pe.Code()
			b.Params = bundleErrorParamsFrom(pe)
		}
		_ = os.Remove(m.bundleArchive(b.ID))
	} else if info, statErr := os.Stat(m.bundleArchive(b.ID)); statErr == nil {
		b.SizeBytes = info.Size()
	}
	if hook != nil {
		hook(b)
	}
	m.writeBundleManifest(b)
	m.mu.Lock()
	delete(m.finishing, b.ID)
	m.mu.Unlock()
	close(run.written)
	m.log.Warn("diagnostics collection finished", "bundle", b.ID, "state", b.State, "code", b.Code, "size_bytes", b.SizeBytes, "err", b.Error)
}

func (m *Manager) bundleArchive(id string) string {
	return filepath.Join(m.BundleDir(), id+".tar.gz")
}

func (m *Manager) bundleManifest(id string) string {
	return filepath.Join(m.BundleDir(), id+".json")
}

func (m *Manager) writeBundleManifest(b Bundle) {
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return
	}
	tmp := m.bundleManifest(b.ID) + ".tmp"
	err = os.WriteFile(tmp, raw, 0o600)
	if err == nil {
		err = os.Rename(tmp, m.bundleManifest(b.ID))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		delete(m.unsaved, b.ID)
		return
	}
	_ = os.Remove(tmp)
	if m.unsaved == nil {
		m.unsaved = map[string]Bundle{}
	}
	m.unsaved[b.ID] = b
	for len(m.unsaved) > maxUnsavedBundles {
		oldest := ""
		for id, kept := range m.unsaved {
			if oldest == "" || kept.CreatedAt.Before(m.unsaved[oldest].CreatedAt) {
				oldest = id
			}
		}
		delete(m.unsaved, oldest)
	}
}

// maxUnsavedBundles bounds the collections kept in memory without a manifest.
const maxUnsavedBundles = 16

// Bundles are the kept collections, newest first.
func (m *Manager) Bundles() []Bundle {
	out := []Bundle{}
	listed := map[string]bool{}
	entries, _ := os.ReadDir(m.BundleDir())
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		if b, ok := m.Bundle(id); ok {
			out = append(out, b)
			listed[id] = true
		}
	}
	m.mu.Lock()
	for id, b := range m.unsaved {
		if !listed[id] {
			out = append(out, b)
		}
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// Bundle reads one collection's manifest. A manifest still running that no
// build here owns is read as failed with DIAGNOSTICS_COLLECTION_INTERRUPTED:
// the process that built it stopped first (RunTerm also writes it so).
func (m *Manager) Bundle(id string) (Bundle, bool) {
	if !validID(id) {
		return Bundle{}, false
	}
	for again := false; ; again = true {
		b, ok := m.readBundle(id)
		if !ok || b.State != "running" || m.owns(id) {
			return b, ok
		}
		if again {
			// Read after the owner let go: its outcome was written first.
			return interruptedBundle(b), true
		}
	}
}

// readBundle is the collection's manifest as last written.
func (m *Manager) readBundle(id string) (Bundle, bool) {
	m.mu.Lock()
	unsaved, isUnsaved := m.unsaved[id]
	m.mu.Unlock()
	if isUnsaved {
		// Newer than any manifest on disk: that write is the one that failed.
		return unsaved, true
	}
	raw, err := os.ReadFile(m.bundleManifest(id))
	if err != nil {
		return Bundle{}, false
	}
	var b Bundle
	if json.Unmarshal(raw, &b) != nil {
		return Bundle{}, false
	}
	return b, true
}

// SuggestScope returns the server's recommended deployments and nodes for a
// new diagnostics collection based on the last SuggestedScopeWindow.
func (m *Manager) SuggestScope(ctx context.Context) SuggestedScope {
	empty := SuggestedScope{
		WindowSeconds:       int(SuggestedScopeWindow.Seconds()),
		DeploymentIDs:       []uint{},
		FailedDeploymentIDs: []uint{},
		NodeUUIDs:           []string{},
	}
	if m == nil || m.sources == nil {
		return empty
	}
	since := m.now().Add(-SuggestedScopeWindow)
	got, err := m.sources.SuggestScope(ctx, since, MaxBundleInstances, MaxBundleNodes)
	if err != nil {
		return empty
	}
	if got.WindowSeconds <= 0 {
		got.WindowSeconds = int(SuggestedScopeWindow.Seconds())
	}
	if got.DeploymentIDs == nil {
		got.DeploymentIDs = []uint{}
	}
	if got.FailedDeploymentIDs == nil {
		got.FailedDeploymentIDs = []uint{}
	}
	if got.NodeUUIDs == nil {
		got.NodeUUIDs = []string{}
	}
	return got
}

// OpenBundle opens a ready collection's archive.
func (m *Manager) OpenBundle(id string) (*os.File, Bundle, error) {
	b, ok := m.Bundle(id)
	if !ok || b.State != "ready" {
		return nil, b, os.ErrNotExist
	}
	f, err := os.Open(m.bundleArchive(id))
	return f, b, err
}

func validID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func sortedUnique(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// sweepBundles removes collections older than keep.
func sweepBundles(dir string, keep time.Duration, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		info, err := e.Info()
		if err == nil && now.Sub(info.ModTime()) > keep {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
