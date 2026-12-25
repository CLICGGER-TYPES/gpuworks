package diagnostics

import (
	"context"
	"os"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// A collection the API starts runs within the leadership term that leads
// when it is asked for (StartBundle): its records, the nodes it asks and the
// files it writes are the leading member's, and it is not carried on into
// another term. As the term ends the collection is stopped; it fails with
// DIAGNOSTICS_COLLECTION_TERM_ENDED within the final-write limit even when a
// source does not stop on its context, and the administrator starts a new
// one on the member that leads. A collection a process left running when it
// stopped reads as failed with DIAGNOSTICS_COLLECTION_INTERRUPTED, and each
// term writes it so as it begins.

// runningBundle is the collection being built.
type runningBundle struct {
	// begun is the collection as recorded when it started.
	begun Bundle
	// ctx is the term's for one StartBundle started, nil for CollectNow;
	// cancel stops it.
	ctx    context.Context
	cancel context.CancelFunc
	// done is closed when the build has returned.
	done chan struct{}
	// written is closed when the first outcome's manifest is written.
	written chan struct{}
	// finished is set, under Manager.mu, by the first outcome written;
	// kept says that outcome keeps the archive (ready).
	finished, kept bool
}

// outcome is the build's result as the collection keeps it: a build the
// term's end stopped failed for that reason, whatever its parts came to.
func (r *runningBundle) outcome(err error) error {
	if r.ctx != nil && r.ctx.Err() != nil {
		return errCollectionTermEnded()
	}
	return err
}

func errCollectionTermEnded() error {
	return messages.NewProductError(messages.ErrorDiagnosticsCollectionTermEnded,
		"this server stopped leading before the diagnostics collection finished; start a new collection", nil)
}

// interruptedBundle is b, found running with no build here, as it is read:
// failed, its process having stopped first.
func interruptedBundle(b Bundle) Bundle {
	b.State, b.Code = "failed", messages.ErrorDiagnosticsCollectionInterrupted
	b.Error = "the server that ran this diagnostics collection stopped before it finished; start a new collection"
	return b
}

// inTerm reports that RunTerm holds a term.
func (m *Manager) inTerm() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.term != nil
}

// owns reports that the collection id is being built here, or that its
// outcome is being written here.
func (m *Manager) owns(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bundle != nil && m.bundle.begun.ID == id || m.finishing[id] != nil
}

// stopBundle ends run with the term: its context is the term's and has
// ended, so the build returns and writes its outcome; one that has not by
// the final-write limit (final) is written failed here, and the build's late
// outcome is dropped (finishBundle).
func (m *Manager) stopBundle(final context.Context, run *runningBundle) {
	run.cancel()
	select {
	case <-run.done:
	case <-final.Done():
		m.log.Warn("diagnostics collection did not stop with its term; recorded as ended", "bundle", run.begun.ID)
		m.finishBundle(run, run.begun, errCollectionTermEnded())
	}
}

// repairBundles writes the collections a stopped process left running as
// failed (interruptedBundle), so the manifest on disk says what a read says.
func (m *Manager) repairBundles() {
	entries, err := os.ReadDir(m.BundleDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !validID(id) {
			continue
		}
		if raw, ok := m.readBundle(id); !ok || raw.State != "running" {
			continue
		}
		// Read as Bundle does, so a build that is just finishing is read
		// to its outcome rather than overwritten.
		b, ok := m.Bundle(id)
		if !ok || b.Code != messages.ErrorDiagnosticsCollectionInterrupted {
			continue
		}
		m.writeBundleManifest(b)
		m.log.Warn("diagnostics collection left running by a stopped server recorded as interrupted", "bundle", id,
			"started", b.CreatedAt.UTC().Format(time.RFC3339))
	}
}
