package diagnostics

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

	"gpuworks.ai/gpuworks/internal/server/logstore"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
	"gpuworks.ai/gpuworks/internal/server/uxstore"
	"gpuworks.ai/gpuworks/internal/version"
)

// SnapshotStore reads the database records a diagnostics collection includes.
type SnapshotStore interface {
	InstanceNodes(uuids []string) ([]string, error)
	DeploymentInstances(ids []uint) ([]string, error)
	// DeploymentStartup leaves PreparationNodes out: the records do not hold
	// the nodes a deployment without an instance is prepared on.
	DeploymentStartup(id uint) (StartupRecords, error)
	EventInstances(id uint, from, to time.Time, limit int) ([]StartupInstance, error)
	SuggestScope(ctx context.Context, since time.Time, maxDeployments, maxNodes int) (SuggestedScope, error)
	SnapshotRecords(ctx context.Context, scope SnapshotScope) (docs map[string]any, depIDs []uint, err error)
}

// ServerSources is what a diagnostics collection reads of this server.
type ServerSources struct {
	Store    SnapshotStore
	OpenNode func(ctx context.Context, uuid string, sessions []string) (io.ReadCloser, error)
	// PreparationNodes are the nodes a deployment's image and models are
	// prepared on; nil knows none (a server that is not running).
	PreparationNodes func(deploymentID uint) []string
	Logs             logstore.Store
	UX               *uxstore.Store
	LogFile          string
	DataDir          string
	// BackupsDir is the installation's upgrade backups; empty when the server
	// was not installed with a server.yaml beside them.
	BackupsDir string
}

// snapshotRequestsPerScope bounds the request records per deployment read for
// a diagnostics bundle snapshot.
const snapshotRequestsPerScope = 10000

func (s ServerSources) OpenNodeFiles(ctx context.Context, uuid string, sessions []string) (io.ReadCloser, error) {
	if s.OpenNode == nil {
		return nil, errors.New("the server is not running; nodes cannot be asked")
	}
	return s.OpenNode(ctx, uuid, sessions)
}

// InstanceLogs pages the instance's lines newest first until max bytes, then
// writes what it kept oldest first: a long log keeps its latest part.
func (s ServerSources) InstanceLogs(ctx context.Context, uuid string, from, to time.Time, w io.Writer, max int64) (bool, error) {
	var kept []logstore.Entry
	var size int64
	filter := logstore.Filter{Instances: []string{uuid}, FromMS: from.UnixMilli(), ToMS: to.UnixMilli(), Limit: logstore.MaxLimit}
	truncated := false
	for size < max {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		page, err := s.Logs.Search(filter)
		if err != nil {
			return false, err
		}
		for _, e := range page.Entries {
			line := int64(len(e.Line)) + 48
			if size+line > max {
				truncated = true
				break
			}
			size += line
			kept = append(kept, e)
		}
		if truncated || !page.Truncated || len(page.Entries) == 0 {
			break
		}
		last := page.Entries[len(page.Entries)-1]
		filter.CursorTS, filter.CursorID = last.TimeMS, last.ID
	}
	for i := len(kept) - 1; i >= 0; i-- {
		e := kept[i]
		if _, err := fmt.Fprintf(w, "%s %s %s\n", time.UnixMilli(e.TimeMS).UTC().Format(time.RFC3339Nano), e.Level, e.Line); err != nil {
			return truncated, err
		}
	}
	return truncated, nil
}

func (s ServerSources) InstanceNodes(uuids []string) ([]string, error) {
	if s.Store == nil {
		return nil, errors.New("diagnostics store is not configured")
	}
	return s.Store.InstanceNodes(uuids)
}

func (s ServerSources) DeploymentInstances(ids []uint) ([]string, error) {
	if s.Store == nil {
		return nil, errors.New("diagnostics store is not configured")
	}
	return s.Store.DeploymentInstances(ids)
}

func (s ServerSources) DeploymentStartup(id uint) (StartupRecords, error) {
	if s.Store == nil {
		return StartupRecords{}, errors.New("diagnostics store is not configured")
	}
	records, err := s.Store.DeploymentStartup(id)
	if err == nil && s.PreparationNodes != nil {
		records.PreparationNodes = s.PreparationNodes(id)
	}
	return records, err
}

func (s ServerSources) EventInstances(id uint, from, to time.Time, limit int) ([]StartupInstance, error) {
	if s.Store == nil {
		return nil, errors.New("diagnostics store is not configured")
	}
	return s.Store.EventInstances(id, from, to, limit)
}

func (s ServerSources) SuggestScope(ctx context.Context, since time.Time, maxDeployments, maxNodes int) (SuggestedScope, error) {
	if s.Store == nil {
		return SuggestedScope{}, errors.New("diagnostics store is not configured")
	}
	return s.Store.SuggestScope(ctx, since, maxDeployments, maxNodes)
}

// Snapshot is the records a supporter would otherwise ask for one by one:
// every node (hardware, runtime, versions, state), the chosen deployments and
// instances with their events in the window, the image and model file rows of
// the chosen nodes, storages, settings, and the chosen deployments' request
// records.
func (s ServerSources) Snapshot(ctx context.Context, scope SnapshotScope) (map[string]any, error) {
	if s.Store == nil {
		return nil, errors.New("diagnostics store is not configured")
	}
	docs, depIDs, err := s.Store.SnapshotRecords(ctx, scope)
	if err != nil {
		return nil, err
	}
	if docs == nil {
		docs = map[string]any{}
	}
	docs["server"] = map[string]any{
		"version":     version.String(),
		"edition":     version.Edition,
		"go":          runtime.Version(),
		"os":          runtime.GOOS,
		"arch":        runtime.GOARCH,
		"window_from": scope.From.UTC().Format(time.RFC3339),
		"window_to":   scope.To.UTC().Format(time.RFC3339),
	}
	if s.UX != nil {
		requests := map[string][]uxrecord.Request{}
		for _, id := range depIDs {
			var rows []uxrecord.Request
			cursor := ""
			for len(rows) < snapshotRequestsPerScope {
				page, next, err := s.UX.Requests(ctx, uxstore.RequestQuery{DeploymentID: id, FromMS: scope.From.UnixMilli(), ToMS: scope.To.UnixMilli(), Limit: uxstore.MaxRequestLimit, Cursor: cursor})
				if err != nil {
					break
				}
				rows = append(rows, page...)
				if next == "" {
					break
				}
				cursor = next
			}
			requests[strconv.FormatUint(uint64(id), 10)] = rows
		}
		docs["requests"] = requests
	}
	return docs, nil
}

// ServerLogFiles are the log file and the rotated generations beside it,
// newest first.
func (s ServerSources) ServerLogFiles() []string {
	if s.LogFile == "" {
		return nil
	}
	out := []string{s.LogFile}
	for i := 1; ; i++ {
		name := s.LogFile + "." + strconv.Itoa(i)
		if _, err := os.Stat(name); err != nil {
			return out
		}
		out = append(out, name)
	}
}

// ServerDirs are the data directory, the log file's directory, the
// installation's backups and SQLite's temporary directory: each one a full
// filesystem stops the server from writing.
func (s ServerSources) ServerDirs() []ServerDir {
	var out []ServerDir
	seen := map[string]bool{}
	add := func(kind, dir string) {
		if dir == "" || seen[dir] {
			return
		}
		seen[dir] = true
		out = append(out, ServerDir{Kind: kind, Path: dir})
	}
	add("data", s.DataDir)
	if s.LogFile != "" {
		add("logs", filepath.Dir(s.LogFile))
	}
	add("backups", s.BackupsDir)
	if dir, err := filepath.Abs(SQLiteTempDir()); err == nil {
		add("sqlite_tmp", dir)
	}
	return out
}

func (s ServerSources) Version() string { return version.String() }
