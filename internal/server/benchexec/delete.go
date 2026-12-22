package benchexec

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// DeleteRuns reads a run and its points and deletes both in the caller's
// tenant; *store.TenantStore is one.
type DeleteRuns interface {
	GetBenchmarkRun(id uint) (*store.BenchmarkRun, error)
	ListBenchmarkPoints(runID uint) ([]store.BenchmarkPoint, error)
	DeleteBenchmarkRun(id uint) error
}

// Deleter is the use case of deleting a finished run.
type Deleter struct {
	runs        DeleteRuns
	artifactDir string
	sync        DesiredStateSync
}

// NewDeleter is the delete use case over a tenant's runs, this member's
// artifact directory (empty: it keeps no detail) and the sync that reaches
// the node that ran the load, which may be nil.
func NewDeleter(runs DeleteRuns, artifactDir string, sync DesiredStateSync) *Deleter {
	return &Deleter{runs: runs, artifactDir: artifactDir, sync: sync}
}

// Delete removes a run with its points, then this member's per-request
// detail files and staging of it, then syncs the node its load came from. A
// file that cannot be removed or a node that cannot be reached does not stop
// it. It is KindNotFound when there is no such run in the tenant and
// KindConflict (BENCHMARK_ACTIVE) when the run has not finished; then, and
// when a read or the delete fails, no file is removed and no node told.
func (d *Deleter) Delete(ctx context.Context, id uint) error {
	run, err := d.runs.GetBenchmarkRun(id)
	if errors.Is(err, store.ErrNotFound) {
		return notFound(err)
	}
	if err != nil {
		return internal(err)
	}
	// Read before the delete, which removes the points too.
	points, err := d.runs.ListBenchmarkPoints(id)
	if err != nil {
		return internal(err)
	}
	if err := d.runs.DeleteBenchmarkRun(id); errors.Is(err, store.ErrBenchmarkActive) {
		return conflict(err)
	} else if err != nil {
		return internal(err)
	}
	d.removeDetail(id, points)
	if run.LoadOrigin != "server" && d.sync != nil {
		_ = d.sync.SyncNodeContext(ctx, run.LoadOrigin)
	}
	return nil
}

// removeDetail removes this member's staging and detail files of run id.
func (d *Deleter) removeDetail(id uint, points []store.BenchmarkPoint) {
	root := filepath.Clean(d.artifactDir)
	if root == "." {
		return
	}
	RemoveRunDetailStaging(root, id)
	for _, point := range points {
		// This member's copy, under the name the reference resolves to
		// (ADR 0118 decisions 13 and 14).
		if path, ok := ResolveDetail(root, point.DetailPath, id, point.Seq); ok {
			_ = os.Remove(path)
		}
	}
}
