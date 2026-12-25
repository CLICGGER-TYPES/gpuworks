package batch

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"time"
)

// HeldInputNotHere is the code an unfinished batch carries while its input
// file is not on this server's disk (Config.FilesElsewhere) and no reachable
// member holds its bytes (ADR 0120 decision 1.3): the batch is neither
// started nor failed, and the executor that finds or fetches the file clears
// it.
const HeldInputNotHere = "input_file_not_on_member"

// holdRecheck spaces the looks of a held batch for its input file.
const holdRecheck = time.Minute

// awaitInput holds a batch whose input file is not here until the file is,
// and reports whether the batch is to be executed now. It holds no executor
// slot while it waits. What needs no input file is not held: a cancelled
// batch ends as cancelled and a batch past its completion window as expired,
// each with the results this server has. It reports false as well when the
// batch ended elsewhere or the service stops.
func (s *Service) awaitInput(ctx context.Context, b Batch, h *handle) bool {
	cancelled := h.cancel
	for {
		path, err := s.filePath(b.InputFileID)
		if err != nil {
			return true // the executor reports a malformed id as it always has
		}
		_, err = os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) && s.fetchInput(ctx, b) {
			err = nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			if b.ErrorCode == HeldInputNotHere {
				if err := s.repo.Hold(b.ID, "", ""); err != nil {
					s.cfg.Log.Warn("batch: clear the hold", "batch", b.ID, "err", err)
				}
			}
			return true
		}
		now := s.cfg.Clock.Now()
		switch {
		case b.Status == StatusCancelling:
			(&run{svc: s, b: b, h: h}).endWithoutInput(ctx, StatusCancelled)
			return false
		case !b.ExpiresAt.After(now):
			(&run{svc: s, b: b, h: h}).endWithoutInput(ctx, StatusExpired)
			return false
		}
		if b.ErrorCode != HeldInputNotHere {
			s.cfg.Log.Warn("batch: held: the input file is not on this server and no reachable member holds it", "batch", b.ID, "file", b.InputFileID)
			if err := s.repo.Hold(b.ID, HeldInputNotHere, "the input file is not on this server's disk and no reachable member holds it; the batch resumes once one does"); err != nil {
				s.cfg.Log.Warn("batch: hold", "batch", b.ID, "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-cancelled:
			cancelled = nil // RequestCancel wrote the status; the next read sees it
		case <-s.cfg.Clock.After(min(b.ExpiresAt.Sub(now), holdRecheck)):
		}
		fresh, err := s.repo.GetBatch(b.TenantID, b.ID)
		if err != nil || Terminal(fresh.Status) {
			return false
		}
		b = fresh
	}
}

// endWithoutInput ends a batch that is not executed here as status
// (cancelled or expired) with the results this server holds or can fetch
// from replicated segments. Without the input file the requests that have no
// result get no line of their own.
func (r *run) endWithoutInput(ctx context.Context, status string) {
	p, err := r.openOrRestorePartial(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		r.fail(r.svc.cfg.Clock.Now(), "results_unreadable", "the partial results cannot be read: "+err.Error())
		return
	}
	r.p = p
	_ = p.close()
	r.finish(ctx, status)
}

// fetchInput brings the input file of b from a member that holds it, and
// reports whether it is here now. A failure is logged; the batch is held and
// looked at again.
func (s *Service) fetchInput(ctx context.Context, b Batch) bool {
	if !s.cfg.Materials.Replicated() {
		return false
	}
	f, err := s.repo.GetFile(b.TenantID, b.InputFileID)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			s.cfg.Log.Warn("batch: read the input file's row", "batch", b.ID, "file", b.InputFileID, "err", err)
		}
		return false
	}
	here, _, err := s.ensureLocal(ctx, f)
	if err != nil && ctx.Err() == nil {
		s.cfg.Log.Warn("batch: fetch the input file from another member", "batch", b.ID, "file", f.ID, "err", err)
	}
	return here
}
