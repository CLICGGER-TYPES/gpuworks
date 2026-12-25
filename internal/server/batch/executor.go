package batch

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"sync"
	"time"
)

// execute runs one batch to its end, or to the service's shutdown, from
// which the next start resumes it.
func (s *Service) execute(ctx context.Context, b Batch, h *handle) {
	// A batch whose input file is on another server waits for it without
	// taking an executor slot (hold.go).
	if s.cfg.FilesElsewhere {
		fresh, err := s.repo.GetBatch(b.TenantID, b.ID)
		if err != nil || Terminal(fresh.Status) || !s.awaitInput(ctx, fresh, h) {
			return
		}
	}
	// A batch waits for an executor slot; a cancel while it waits skips the wait.
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-h.cancel:
	case <-ctx.Done():
		return
	}
	fresh, err := s.repo.GetBatch(b.TenantID, b.ID)
	if err != nil || Terminal(fresh.Status) {
		return
	}
	r := &run{svc: s, b: fresh, h: h}
	r.execute(ctx)
}

// run is the execution of one batch.
type run struct {
	svc *Service
	b   Batch
	h   *handle
	p   *partial
	seg *segmenter
}

func (r *run) log(msg string, args ...any) {
	r.svc.cfg.Log.Warn("batch: "+msg, append([]any{"batch", r.b.ID}, args...)...)
}

func (r *run) execute(ctx context.Context) {
	s := r.svc
	now := s.cfg.Clock.Now()
	if r.b.Status == StatusValidating {
		if _, err := s.repo.Start(r.b.ID, now); err != nil {
			r.log("start", "err", err)
			return
		}
		fresh, err := s.repo.GetBatch(r.b.TenantID, r.b.ID)
		if err != nil || Terminal(fresh.Status) {
			return
		}
		r.b = fresh
	}
	p, err := r.openOrRestorePartial(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		r.fail(now, "results_unreadable", "the partial results cannot be read: "+err.Error())
		return
	}
	r.p = p
	if r.b.ErrorCode == HeldResultsLagging {
		if err := s.repo.Hold(r.b.ID, "", ""); err != nil {
			r.log("clear lagging hold", "err", err)
		}
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	r.seg = newSegmenter(ctx, r, cancelRun)
	r.seg.start()
	// ADR 0120 (existing rows): a member resuming a running batch whose
	// partial file pre-dates segment replication seals it as the first
	// segment right away.
	if len(r.b.ResultSegments) == 0 && r.p.offsetNow() > 0 {
		r.seg.sealIfUnsealed()
	}

	status, dispatchErr := r.dispatchUntilStopped(runCtx)
	if dispatchErr == nil && runCtx.Err() == nil && status == StatusExpired {
		dispatchErr = r.expireRest()
	}
	if ctx.Err() != nil || r.seg.conflicted() {
		r.seg.stop()
		if !r.seg.conflicted() {
			// The last checkpoint is what the next term resumes from; it is written
			// within FinalCheckpoint even when the term has ended, so a leader cut
			// off from its database still lets its term end.
			final, cancelFinal := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.FinalCheckpoint)
			r.checkpoint(final)
			cancelFinal()
		}
		_ = p.close()
		return
	}
	if dispatchErr != nil {
		r.seg.stop()
		final, cancelFinal := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.FinalCheckpoint)
		r.checkpoint(final)
		cancelFinal()
		_ = p.close()
		r.fail(s.cfg.Clock.Now(), "input_file_unreadable", "the input file cannot be read: "+dispatchErr.Error())
		return
	}
	final, cancelFinal := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.FinalCheckpoint)
	r.checkpoint(final)
	cancelFinal()
	if r.seg.hasAny() {
		r.seg.sealIfUnsealed()
		if !r.seg.drain(ctx) {
			_ = p.close()
			return
		}
	} else {
		r.seg.stop()
	}
	_ = p.close()
	r.finish(ctx, status)
}

// dispatchUntilStopped decides whether the batch can start and how dispatch
// ends. An expired resume goes straight to finalization with its checkpoint.
func (r *run) dispatchUntilStopped(ctx context.Context) (string, error) {
	sendCtx, stopSend := context.WithCancel(ctx)
	defer stopSend()
	dispCtx, stopDispatch := context.WithCancel(sendCtx)
	defer stopDispatch()
	if r.b.Status == StatusCancelling {
		// Keep the input-file check on a cancelled resume, with dispatch stopped.
		stopDispatch()
		return StatusCancelled, r.dispatch(dispCtx, sendCtx)
	}
	clock := r.svc.cfg.Clock
	remaining := r.b.ExpiresAt.Sub(clock.Now())
	if remaining <= 0 {
		return StatusExpired, nil
	}
	expiry := clock.After(remaining)

	finished := make(chan struct{})
	var workers sync.WaitGroup
	var dispatchErr error
	workers.Go(func() {
		defer close(finished)
		dispatchErr = r.dispatch(dispCtx, sendCtx)
	})
	workers.Go(func() { r.checkpointLoop(ctx, finished) })
	workers.Go(func() { r.seg.sealLoop(ctx, finished) })

	status := r.watch(finished, expiry)
	switch status {
	case StatusExpired:
		stopDispatch()
		stopSend()
	case StatusCancelled:
		stopDispatch()
		// Give requests already in flight their cancellation grace.
		select {
		case <-finished:
		case <-clock.After(r.svc.cfg.CancelGrace):
			stopSend()
		}
	}
	workers.Wait()
	return status, dispatchErr
}

// watch reports which event ended the active batch to its executor.
func (r *run) watch(finished <-chan struct{}, expiry <-chan time.Time) string {
	select {
	case <-finished:
		return StatusCompleted
	case <-r.h.cancel:
		return StatusCancelled
	case <-expiry:
		return StatusExpired
	}
}

// checkpointLoop writes the batch's progress every CheckpointEvery while
// results come in.
func (r *run) checkpointLoop(ctx context.Context, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case <-r.svc.cfg.Clock.After(r.svc.cfg.CheckpointEvery):
			r.checkpoint(ctx)
		}
	}
}

// checkpoint makes the results durable and records the progress: one update
// of the batch's row, and none when nothing arrived since the last.
func (r *run) checkpoint(ctx context.Context) {
	prog, changed, err := r.p.checkpoint()
	if err != nil {
		r.log("checkpoint", "err", err)
		return
	}
	if !changed {
		return
	}
	if err := r.svc.repo.SaveProgress(ctx, r.b.ID, prog); err != nil {
		r.log("save progress", "err", err)
	}
}

// requestLine is a request of the input file as the executor needs it.
type requestLine struct {
	CustomID string          `json:"custom_id"`
	URL      string          `json:"url"`
	Body     json.RawMessage `json:"body"`
}

// dispatch reads the input file in order and runs the requests that have no
// result yet, PerBatch at a time, until it ends or dispCtx is done; it returns
// when every request it started has finished.
func (r *run) dispatch(dispCtx, sendCtx context.Context) error {
	path, err := r.svc.filePath(r.b.InputFileID)
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	rd := bufio.NewReaderSize(f, 256<<10)
	slots := make(chan struct{}, r.svc.cfg.PerBatch)
	var lines sync.WaitGroup
	defer lines.Wait()
	for dispCtx.Err() == nil {
		raw, err := rd.ReadBytes('\n')
		if raw = bytes.TrimSpace(raw); len(raw) > 0 {
			var l requestLine
			if jerr := json.Unmarshal(raw, &l); jerr != nil {
				return jerr
			}
			if !r.p.has(l.CustomID) {
				for {
					if !r.seg.waitNotLagging(dispCtx) {
						return nil
					}
					select {
					case slots <- struct{}{}:
					case <-dispCtx.Done():
						return nil
					}
					if !r.seg.isLagging() {
						break
					}
					<-slots
				}
				lines.Add(1)
				go func() {
					defer lines.Done()
					defer func() { <-slots }()
					r.process(dispCtx, sendCtx, l)
				}()
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
	return nil
}

// process sends one request until it has a final answer. A request the
// platform could not serve is retried with a growing wait; it stops being
// retried when the batch is cancelled or expires, and is recorded then only
// if it got an answer. A request for a model served only by stopped
// deployments, which the gateway refuses as unknown, waits for a start as one
// for a failed deployment waits for a repair. While a request waits, the
// batch's wait board says why.
func (r *run) process(dispCtx, sendCtx context.Context, l requestLine) {
	s := r.svc
	body := withModel(l.Body, r.b.Model)
	model := requestModel(body)
	waiting := false
	defer func() {
		if waiting {
			r.h.waits.settled(model)
		}
	}()
	for attempt := 0; ; attempt++ {
		select {
		case s.global <- struct{}{}:
		case <-dispCtx.Done():
			return
		}
		// select picks at random when both are ready: a slot freed in the
		// same instant as a cancel or the expiry must not start an attempt.
		if dispCtx.Err() != nil {
			<-s.global
			return
		}
		attemptCtx, cancel := context.WithTimeout(sendCtx, s.cfg.AttemptTimeout)
		reply := s.send.Send(attemptCtx, r.b.Owner(), l.URL, body)
		cancel()
		<-s.global
		if reply.Err != nil && sendCtx.Err() != nil {
			return // aborted by the expiry, a cancel's grace or a shutdown
		}
		v, code, message := classify(reply)
		if v == verdictFail && reply.Status == http.StatusNotFound && s.modelStopped(r.b.TenantID, model) {
			v = verdictRetry
		}
		switch v {
		case verdictDone:
			r.record(l.CustomID, encodeResult(r.b.ID, l.CustomID, reply, nil), true)
			return
		case verdictFail:
			r.record(l.CustomID, encodeResult(r.b.ID, l.CustomID, reply, &resultError{Code: code, Message: message}), false)
			return
		}
		r.h.waits.retrying(model, !waiting, reply, s.cfg.Clock.Now())
		waiting = true
		select {
		case <-dispCtx.Done():
			return
		case <-s.cfg.Clock.After(s.cfg.Jitter(backoff(attempt, s.cfg.RetryBase, s.cfg.RetryCap, reply.RetryAfter))):
		}
	}
}

// withModel is body with its "model" set to model, the batch's override; a
// batch without one, or a body that is not a JSON object, goes as it is.
func withModel(body []byte, model string) []byte {
	if model == "" {
		return body
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return body
	}
	name, _ := json.Marshal(model)
	fields["model"] = name
	out, err := json.Marshal(fields)
	if err != nil {
		return body
	}
	return out
}

func (r *run) record(customID string, line []byte, succeeded bool) {
	if err := r.p.append(customID, line, succeeded); err != nil {
		r.log("write a result", "err", err)
		return
	}
	r.seg.maybeSealOnAppend()
}

// finish ends the batch: it splits the results into the output and error
// files and records the end. On a member of a control-plane cluster the
// files are recorded only once a majority of the members hold them (ADR 0120
// decision 1.6); until then the batch stays unfinished, and a term that
// ends first leaves it to the next, which assembles the same files again.
func (r *run) finish(ctx context.Context, status string) {
	s := r.svc
	if status != StatusCancelled {
		if err := s.repo.BeginFinalize(r.b.ID, s.cfg.Clock.Now()); err != nil {
			r.log("begin finalize", "err", err)
		}
	}
	outID, errID := outputFileID(r.b.ID, "output"), outputFileID(r.b.ID, "error")
	outPath, _ := s.filePath(outID)
	errPath, _ := s.filePath(errID)
	res, err := assemble(s.partialPath(r.b.ID), outPath, errPath)
	if err != nil {
		r.fail(s.cfg.Clock.Now(), "results_unreadable", "the results cannot be assembled: "+err.Error())
		return
	}
	now := s.cfg.Clock.Now()
	fin := Finish{Status: status, At: now, Completed: res.completed, Failed: res.failed}
	if res.completed > 0 {
		fin.Output = &File{ID: outID, UserID: r.b.UserID, APIKeyID: r.b.APIKeyID, Purpose: PurposeOutput, Filename: r.b.ID + "_output.jsonl", Bytes: res.outBytes, CreatedAt: now}
	}
	if res.failed > 0 {
		fin.Error = &File{ID: errID, UserID: r.b.UserID, APIKeyID: r.b.APIKeyID, Purpose: PurposeOutput, Filename: r.b.ID + "_error.jsonl", Bytes: res.errBytes, CreatedAt: now}
	}
	for _, f := range []*File{fin.Output, fin.Error} {
		if f == nil {
			continue
		}
		path, _ := s.filePath(f.ID)
		digest, err := fileDigest(path)
		if err != nil {
			r.fail(s.cfg.Clock.Now(), "results_unreadable", "the results cannot be read: "+err.Error())
			return
		}
		f.SHA256 = digest
		if !r.holdOutput(ctx, f, path) {
			return
		}
	}
	if err := s.repo.Finish(r.b.ID, fin); err != nil && !errors.Is(err, ErrTerminal) {
		r.log("finish", "err", err)
		return
	}
	_ = os.Remove(s.partialPath(r.b.ID))
}

// expireRest gives every request without a result the error batch_expired.
func (r *run) expireRest() error {
	path, err := r.svc.filePath(r.b.InputFileID)
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	rd := bufio.NewReaderSize(f, 256<<10)
	for {
		raw, err := rd.ReadBytes('\n')
		if raw = bytes.TrimSpace(raw); len(raw) > 0 {
			var l requestLine
			if jerr := json.Unmarshal(raw, &l); jerr != nil {
				return jerr
			}
			if !r.p.has(l.CustomID) {
				r.record(l.CustomID, encodeFailure(r.b.ID, l.CustomID, "batch_expired", "the batch expired before the request was completed"), false)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// fail ends the batch as failed, for a reason of the platform's own.
func (r *run) fail(at time.Time, code, message string) {
	r.log("failed", "code", code, "message", message)
	completed, failed := 0, 0
	if r.p != nil {
		completed, failed = r.p.counts()
	}
	err := r.svc.repo.Finish(r.b.ID, Finish{Status: StatusFailed, At: at, Completed: completed, Failed: failed, ErrorCode: code, ErrorMessage: message})
	if err != nil && !errors.Is(err, ErrTerminal) {
		r.log("finish", "err", err)
	}
}

// outputHoldRetry spaces the attempts to have a majority of the members hold
// an output or error file.
const outputHoldRetry = 30 * time.Second

// holdOutput has a majority of the members hold the output or error file f
// at path, trying again until they do, and reports false when ctx ended
// first.
func (r *run) holdOutput(ctx context.Context, f *File, path string) bool {
	for {
		err := r.svc.holdOnMajority(ctx, f.SHA256, path, f.Bytes)
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		r.log("a result file did not reach a majority of the control-plane members; trying again", "file", f.ID, "bytes", f.Bytes, "err", err)
		select {
		case <-ctx.Done():
			return false
		case <-r.svc.cfg.Clock.After(outputHoldRetry):
		}
	}
}
