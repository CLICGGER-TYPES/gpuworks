package batch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// Failover with error-only results (empty output file) preserves all error
// lines and sets only ErrorFileID (OutputFileID empty).
func TestFailoverPreservesErrorLinesWithEmptyOutput(t *testing.T) {
	replicas := newFakeReplicas()
	repo := newMemRepo()
	clock := newFakeClock()
	gate := make(chan struct{})

	failHandler := func(blockOn string) func(context.Context, Owner, string, []byte) Reply {
		return func(ctx context.Context, _ Owner, _ string, body []byte) Reply {
			if blockOn != "" && strings.Contains(string(body), `"`+blockOn+`"`) {
				select {
				case <-gate:
				case <-ctx.Done():
					return Reply{Err: ctx.Err()}
				}
			}
			return Reply{Status: 400, Body: []byte(`{"error":{"message":"invalid input"}}`)}
		}
	}

	cfg := Config{
		Dir:            t.TempDir(),
		PerBatch:       1,
		Clock:          clock,
		Jitter:         func(d time.Duration) time.Duration { return d },
		FilesElsewhere: true,
		Materials:      memberdata.NewMaterials(replicas),
		SegmentBytes:   150,
		SegmentEvery:   60 * time.Second,
	}
	svcA := New(repo, &fakeSender{handle: failHandler("q2")}, cfg)
	ctxA, cancelA := context.WithCancel(context.Background())
	if err := svcA.Start(ctxA); err != nil {
		t.Fatal(err)
	}
	f, err := svcA.Upload(t.Context(), testOwner, "in.jsonl", strings.NewReader(inputLines(4)))
	if err != nil {
		t.Fatal(err)
	}
	b, err := svcA.CreateBatch(testOwner, CreateRequest{InputFileID: f.ID, Endpoint: EndpointChat, CompletionWindow: "24h"})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "segment 0 committed", func() bool {
		got, _ := repo.GetBatch(b.TenantID, b.ID)
		return len(got.ResultSegments) >= 1
	})
	cancelA()
	svcA.Wait()

	// Leader B with fresh empty dir finishes the batch.
	cfgB := cfg
	cfgB.Dir = t.TempDir()
	sendB := &fakeSender{handle: failHandler("")}
	svcB := New(repo, sendB, cfgB)
	ctxB, cancelB := context.WithCancel(context.Background())
	defer func() {
		cancelB()
		svcB.Wait()
	}()
	if err := svcB.Start(ctxB); err != nil {
		t.Fatal(err)
	}
	var done Batch
	eventually(t, "completed with error file only", func() bool {
		done, _ = repo.GetBatch(b.TenantID, b.ID)
		return done.Status == StatusCompleted
	})
	if done.OutputFileID != "" || done.ErrorFileID == "" || done.Completed != 0 || done.Failed != 4 {
		t.Fatalf("done = %+v", done)
	}
	errPath, _ := svcB.filePath(done.ErrorFileID)
	errLines := readResultLines(t, errPath)
	if len(errLines) != 4 {
		t.Fatalf("error lines = %d, want 4", len(errLines))
	}
}

// Cancel and expire across failover preserve replicated segments into the
// final output/error files (including when the input file is unreachable on
// the new leader during cancel).
func TestCancelAndExpireAcrossFailoverPreserveSegments(t *testing.T) {
	for _, tc := range []struct {
		name          string
		cancel        bool
		hideInput     bool
		wantStatus    string
		wantCompleted int
		wantMinFailed int
	}{
		{"cancel with input available", true, false, StatusCancelled, 2, 0},
		{"cancel without input (endWithoutInput)", true, true, StatusCancelled, 2, 0},
		{"expire across failover", false, false, StatusExpired, 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replicas := newFakeReplicas()
			repo := newMemRepo()
			clock := newFakeClock()
			gate := make(chan struct{})
			sendA := &fakeSender{handle: func(ctx context.Context, _ Owner, _ string, body []byte) Reply {
				if strings.Contains(string(body), `"q2"`) {
					select {
					case <-gate:
					case <-ctx.Done():
						return Reply{Err: ctx.Err()}
					}
				}
				return okReply(`{"ok":true}`)
			}}
			cfgA := Config{
				Dir:            t.TempDir(),
				PerBatch:       1,
				Clock:          clock,
				Jitter:         func(d time.Duration) time.Duration { return d },
				FilesElsewhere: true,
				Materials:      memberdata.NewMaterials(replicas),
				SegmentBytes:   150,
				SegmentEvery:   60 * time.Second,
			}
			svcA := New(repo, sendA, cfgA)
			ctxA, cancelA := context.WithCancel(context.Background())
			if err := svcA.Start(ctxA); err != nil {
				t.Fatal(err)
			}
			f, err := svcA.Upload(t.Context(), testOwner, "in.jsonl", strings.NewReader(inputLines(4)))
			if err != nil {
				t.Fatal(err)
			}
			b, err := svcA.CreateBatch(testOwner, CreateRequest{InputFileID: f.ID, Endpoint: EndpointChat, CompletionWindow: "1h"})
			if err != nil {
				t.Fatal(err)
			}
			eventually(t, "segment 0 committed", func() bool {
				got, _ := repo.GetBatch(b.TenantID, b.ID)
				return len(got.ResultSegments) >= 1 && sendA.sent() >= 3
			})
			cancelA()
			svcA.Wait()

			if tc.cancel {
				if _, err := repo.RequestCancel(b.TenantID, b.ID, clock.Now()); err != nil {
					t.Fatal(err)
				}
			} else {
				clock.Advance(2 * time.Hour)
			}
			if tc.hideInput {
				// Remove input file from replicas so Leader B enters endWithoutInput,
				// while keeping the replicated result segment available!
				replicas.mu.Lock()
				delete(replicas.held, f.SHA256)
				replicas.mu.Unlock()
			}

			cfgB := cfgA
			cfgB.Dir = t.TempDir()
			svcB := New(repo, &fakeSender{handle: echo}, cfgB)
			ctxB, cancelB := context.WithCancel(context.Background())
			defer func() {
				cancelB()
				svcB.Wait()
			}()
			if err := svcB.Start(ctxB); err != nil {
				t.Fatal(err)
			}
			var done Batch
			eventually(t, "terminal status "+tc.wantStatus, func() bool {
				done, _ = repo.GetBatch(b.TenantID, b.ID)
				return done.Status == tc.wantStatus
			})
			if done.Completed < tc.wantCompleted || done.Failed < tc.wantMinFailed || done.OutputFileID == "" || len(done.ResultSegments) != 0 {
				t.Fatalf("done = %+v", done)
			}
		})
	}
}

// Corrupt or truncated local partial files (including a divergent old leader
// returning after another leader appended a segment, or a corrupt unsealed
// tail) recover cleanly from the replicated segments.
func TestCorruptOrTruncatedPartialFileRecoversFromSegments(t *testing.T) {
	for _, mode := range []string{"truncated", "corrupt_prefix", "corrupt_tail"} {
		t.Run(mode, func(t *testing.T) {
			replicas := newFakeReplicas()
			repo := newMemRepo()
			clock := newFakeClock()
			gate := make(chan struct{})
			cfg := Config{
				Dir:            t.TempDir(),
				PerBatch:       1,
				Clock:          clock,
				Jitter:         func(d time.Duration) time.Duration { return d },
				FilesElsewhere: true,
				Materials:      memberdata.NewMaterials(replicas),
				SegmentBytes:   150,
				SegmentEvery:   60 * time.Second,
			}
			send := &fakeSender{handle: func(ctx context.Context, _ Owner, _ string, body []byte) Reply {
				if strings.Contains(string(body), `"q3"`) {
					select {
					case <-gate:
					case <-ctx.Done():
						return Reply{Err: ctx.Err()}
					}
				}
				return okReply(`{"ok":true}`)
			}}
			svc := New(repo, send, cfg)
			ctx, cancel := context.WithCancel(context.Background())
			if err := svc.Start(ctx); err != nil {
				t.Fatal(err)
			}
			f, err := svc.Upload(t.Context(), testOwner, "in.jsonl", strings.NewReader(inputLines(5)))
			if err != nil {
				t.Fatal(err)
			}
			b, err := svc.CreateBatch(testOwner, CreateRequest{InputFileID: f.ID, Endpoint: EndpointChat, CompletionWindow: "24h"})
			if err != nil {
				t.Fatal(err)
			}
			eventually(t, "segment 0 committed", func() bool {
				got, _ := repo.GetBatch(b.TenantID, b.ID)
				return len(got.ResultSegments) >= 1 && send.sent() >= 4
			})
			cancel()
			svc.Wait()

			mid, _ := repo.GetBatch(b.TenantID, b.ID)
			partialPath := svc.partialPath(b.ID)
			raw, err := os.ReadFile(partialPath)
			if err != nil {
				t.Fatal(err)
			}
			replicated := ReplicatedBytes(mid.ResultSegments)
			switch mode {
			case "truncated":
				if err := os.WriteFile(partialPath, raw[:replicated/2], 0o640); err != nil {
					t.Fatal(err)
				}
			case "corrupt_prefix":
				bad := slices.Clone(raw)
				bad[0] = 'X'
				if err := os.WriteFile(partialPath, bad, 0o640); err != nil {
					t.Fatal(err)
				}
			case "corrupt_tail":
				// Keep prefix intact, append corrupt JSON beyond replicated and
				// point checkpoint_offset past it.
				corrupt := append(slices.Clone(raw[:replicated]), []byte("not-valid-json\n")...)
				if err := os.WriteFile(partialPath, corrupt, 0o640); err != nil {
					t.Fatal(err)
				}
				_ = repo.SaveProgress(t.Context(), b.ID, Progress{Completed: 3, Offset: int64(len(corrupt))})
			}

			svc2 := New(repo, &fakeSender{handle: echo}, cfg)
			ctx2, cancel2 := context.WithCancel(context.Background())
			defer func() {
				cancel2()
				svc2.Wait()
			}()
			if err := svc2.Start(ctx2); err != nil {
				t.Fatal(err)
			}
			var done Batch
			eventually(t, "recovered and completed", func() bool {
				done, _ = repo.GetBatch(b.TenantID, b.ID)
				return done.Status == StatusCompleted
			})
			if done.Completed != 5 || done.Failed != 0 || len(done.ResultSegments) != 0 {
				t.Fatalf("done = %+v", done)
			}
		})
	}
}

// Transient segment fetch failures (ErrNotHeld / ReadForbiddenError while a
// holder has not derived the new wanted set yet) are retried rather than
// failing the batch as results_unreadable.
func TestTransientSegmentFetchFailureRetriesUntilHolderAnswers(t *testing.T) {
	replicas := newFakeReplicas()
	repo := newMemRepo()
	clock := newFakeClock()
	gate := make(chan struct{})
	cfgA := Config{
		Dir:            t.TempDir(),
		PerBatch:       1,
		Clock:          clock,
		Jitter:         func(d time.Duration) time.Duration { return d },
		FilesElsewhere: true,
		Materials:      memberdata.NewMaterials(replicas),
		SegmentBytes:   150,
		SegmentEvery:   60 * time.Second,
	}
	svcA := New(repo, &fakeSender{handle: func(ctx context.Context, _ Owner, _ string, body []byte) Reply {
		if strings.Contains(string(body), `"q2"`) {
			select {
			case <-gate:
			case <-ctx.Done():
				return Reply{Err: ctx.Err()}
			}
		}
		return okReply(`{"ok":true}`)
	}}, cfgA)
	ctxA, cancelA := context.WithCancel(context.Background())
	if err := svcA.Start(ctxA); err != nil {
		t.Fatal(err)
	}
	f, err := svcA.Upload(t.Context(), testOwner, "in.jsonl", strings.NewReader(inputLines(3)))
	if err != nil {
		t.Fatal(err)
	}
	b, err := svcA.CreateBatch(testOwner, CreateRequest{InputFileID: f.ID, Endpoint: EndpointChat, CompletionWindow: "24h"})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "segment 0 committed", func() bool {
		got, _ := repo.GetBatch(b.TenantID, b.ID)
		return len(got.ResultSegments) >= 1
	})
	cancelA()
	svcA.Wait()

	// Leader B has the input file locally, so awaitInput passes immediately,
	// while segment fetch returns ReadForbiddenError initially.
	cfgB := cfgA
	cfgB.Dir = t.TempDir()
	inputBytes, _ := os.ReadFile(filepath.Join(cfgA.Dir, f.ID))
	if err := os.WriteFile(filepath.Join(cfgB.Dir, f.ID), inputBytes, 0o640); err != nil {
		t.Fatal(err)
	}
	replicas.mu.Lock()
	replicas.fetchErr = &memberdata.ReadForbiddenError{Refused: 1, Tried: 1}
	replicas.mu.Unlock()

	svcB := New(repo, &fakeSender{handle: echo}, cfgB)
	ctxB, cancelB := context.WithCancel(context.Background())
	defer func() {
		cancelB()
		svcB.Wait()
	}()
	if err := svcB.Start(ctxB); err != nil {
		t.Fatal(err)
	}
	eventually(t, "segment fetch retry scheduled", func() bool {
		return slices.Contains(clock.delaysSeen(), segmentFetchRetryBase)
	})
	if cur, _ := repo.GetBatch(b.TenantID, b.ID); Terminal(cur.Status) {
		t.Fatalf("batch failed prematurely on transient segment fetch error: %+v", cur)
	}
	// Holder derives wanted set and now answers.
	replicas.mu.Lock()
	replicas.fetchErr = nil
	replicas.mu.Unlock()
	clock.Advance(segmentFetchRetryBase)

	var done Batch
	eventually(t, "batch completes after retry", func() bool {
		done, _ = repo.GetBatch(b.TenantID, b.ID)
		return done.Status == StatusCompleted
	})
	if done.Completed != 3 || len(done.ResultSegments) != 0 {
		t.Fatalf("done = %+v", done)
	}
}

// ADR 0120 (existing rows): a cluster member resuming a running batch whose
// local .results pre-dates segment replication (ResultSegments empty,
// CheckpointOffset > 0) immediately seals the existing partial file as
// segment 0.
func TestLegacyPartialFileIsSealedAsFirstSegmentOnResume(t *testing.T) {
	replicas := newFakeReplicas()
	gate := make(chan struct{})
	// First run without Materials (simulating pre-upgrade member) for 1 line.
	r := newRig(t, Config{PerBatch: 1}, func(ctx context.Context, _ Owner, _ string, body []byte) Reply {
		if strings.Contains(string(body), `"q1"`) {
			select {
			case <-gate:
			case <-ctx.Done():
				return Reply{Err: ctx.Err()}
			}
		}
		return okReply(`{"ok":true}`)
	})
	stop := r.start()
	b := r.batchOf(2)
	eventually(t, "q1 blocked", func() bool { return r.send.sent() == 2 })
	stop()

	mid, _ := r.repo.GetBatch(b.TenantID, b.ID)
	if mid.CheckpointOffset <= 0 || len(mid.ResultSegments) != 0 {
		t.Fatalf("expected legacy checkpoint without segments: %+v", mid)
	}
	// Now restart with Materials enabled (post-upgrade cluster member):
	// existing partial bytes must be sealed into segment 0 immediately without
	// hitting SegmentBytes or advancing the clock.
	cfg2 := r.cfg
	cfg2.Materials = memberdata.NewMaterials(replicas)
	cfg2.FilesElsewhere = true
	cfg2.SegmentBytes = 8 << 20
	cfg2.SegmentEvery = 60 * time.Second
	r.svc = New(r.repo, &fakeSender{handle: func(ctx context.Context, _ Owner, _ string, _ []byte) Reply {
		select {
		case <-gate:
		case <-ctx.Done():
			return Reply{Err: ctx.Err()}
		}
		return okReply(`{"ok":true}`)
	}}, cfg2)
	stop2 := r.start()
	eventually(t, "legacy partial sealed as segment 0", func() bool {
		got, _ := r.repo.GetBatch(b.TenantID, b.ID)
		return len(got.ResultSegments) == 1 && got.ResultSegments[0].Bytes == mid.CheckpointOffset
	})
	close(gate)
	done := r.await(b.ID, StatusCompleted)
	stop2()
	if done.Completed != 2 || len(done.ResultSegments) != 0 {
		t.Fatalf("done = %+v", done)
	}
}

// A stale leader that hits ErrSegmentConflict stops executing without
// finishing or overwriting the batch.
func TestSegmentConflictStopsStaleLeader(t *testing.T) {
	replicas := newFakeReplicas()
	baseRepo := newMemRepo()
	conflictRepo := &conflictOnAppendRepo{memRepo: baseRepo}
	clock := newFakeClock()
	cfg := Config{
		Dir:            t.TempDir(),
		PerBatch:       1,
		Clock:          clock,
		Jitter:         func(d time.Duration) time.Duration { return d },
		FilesElsewhere: true,
		Materials:      memberdata.NewMaterials(replicas),
		SegmentBytes:   50,
		SegmentEvery:   60 * time.Second,
	}
	send := &fakeSender{handle: func(ctx context.Context, _ Owner, _ string, body []byte) Reply {
		if strings.Contains(string(body), `"q1"`) {
			// Give segment 0's conflict time to cancel runCtx before q1 finishes.
			select {
			case <-conflictRepo.conflicted:
				<-ctx.Done()
				return Reply{Err: ctx.Err()}
			case <-ctx.Done():
				return Reply{Err: ctx.Err()}
			}
		}
		return okReply(`{"ok":true}`)
	}}
	conflictRepo.conflicted = make(chan struct{})
	svc := New(conflictRepo, send, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := svc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	f, err := svc.Upload(t.Context(), testOwner, "in.jsonl", strings.NewReader(inputLines(3)))
	if err != nil {
		t.Fatal(err)
	}
	b, err := svc.CreateBatch(testOwner, CreateRequest{InputFileID: f.ID, Endpoint: EndpointChat, CompletionWindow: "24h"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-conflictRepo.conflicted:
	case <-time.After(10 * time.Second):
		t.Fatal("segment conflict never happened")
	}
	cancel()
	svc.Wait()
	got, _ := baseRepo.GetBatch(b.TenantID, b.ID)
	if Terminal(got.Status) {
		t.Fatalf("conflicted stale leader finished batch: %+v", got)
	}
}

type conflictOnAppendRepo struct {
	*memRepo
	once       sync.Once
	conflicted chan struct{}
}

func (c *conflictOnAppendRepo) AppendResultSegment(context.Context, string, ResultSegment, int) error {
	c.once.Do(func() { close(c.conflicted) })
	return ErrSegmentConflict
}

// Sweep removes stale staged segment temp files older than 24h while keeping
// recent temp files and committed batch files.
func TestSweepRemovesStaleSegmentTempFiles(t *testing.T) {
	r := newRig(t, Config{}, echo)
	stale := filepath.Join(r.cfg.Dir, "seg-old.tmp")
	fresh := filepath.Join(r.cfg.Dir, "seg-new.tmp")
	keep := filepath.Join(r.cfg.Dir, "file-000000000000000000000001")
	for _, p := range []string{stale, fresh, keep} {
		if err := os.WriteFile(p, []byte("x"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := r.clock.Now().Add(-25 * time.Hour)
	newTime := r.clock.Now().Add(-time.Hour)
	_ = os.Chtimes(stale, oldTime, oldTime)
	_ = os.Chtimes(fresh, newTime, newTime)
	_ = os.Chtimes(keep, oldTime, oldTime)

	r.svc.sweep()

	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale seg temp file was not removed: %v", err)
	}
	for _, p := range []string{fresh, keep} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s was unexpectedly removed: %v", p, err)
		}
	}
}

func TestSegmentFileNameHelpers(t *testing.T) {
	d := strings.Repeat("a", 64)
	name := SegmentFileName(d)
	if !IsSegmentFile(name) || IsFileID(name) {
		t.Fatalf("SegmentFileName(%s) = %q", d, name)
	}
	got, ok := SegmentFileDigest(name)
	if !ok || got != d {
		t.Fatalf("SegmentFileDigest(%q) = %q, %v", name, got, ok)
	}
	for _, bad := range []string{"file-000000000000000000000001", "seg-short", "seg-" + strings.Repeat("A", 64), "seg-" + strings.Repeat("z", 64), "batch_123.results", fmt.Sprintf("seg-%s.tmp", d)} {
		if IsSegmentFile(bad) {
			t.Errorf("IsSegmentFile(%q) = true, want false", bad)
		}
	}
}
