package batch

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// readResultLines parses a JSONL output or error file into custom_id -> raw line.
func readResultLines(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	out := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		var parsed struct {
			CustomID string `json:"custom_id"`
		}
		if err := json.Unmarshal([]byte(line), &parsed); err != nil {
			t.Fatalf("parse line %q: %v", line, err)
		}
		if _, dup := out[parsed.CustomID]; dup {
			t.Fatalf("duplicate custom_id %q in %s", parsed.CustomID, path)
		}
		out[parsed.CustomID] = line
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// controlledReplicas extends fakeReplicas with a gate to pause Hold calls
// deterministically for testing lag pause/resume (ADR 0120 decision 1.5).
type controlledReplicas struct {
	*fakeReplicas
	gateMu    sync.Mutex
	gateOn    bool
	holdEnter chan string
	holdAllow chan struct{}
}

func newControlledReplicas() *controlledReplicas {
	return &controlledReplicas{
		fakeReplicas: newFakeReplicas(),
		holdEnter:    make(chan string, 64),
		holdAllow:    make(chan struct{}, 64),
	}
}

func (c *controlledReplicas) setGated(on bool) {
	c.gateMu.Lock()
	c.gateOn = on
	c.gateMu.Unlock()
}

func (c *controlledReplicas) Hold(ctx context.Context, digest, path string, size int64) error {
	c.gateMu.Lock()
	gated := c.gateOn
	c.gateMu.Unlock()
	if gated {
		c.holdEnter <- digest
		select {
		case <-c.holdAllow:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return c.fakeReplicas.Hold(ctx, digest, path, size)
}

// ADR 0120 decision 1.4 & step 4: leader A executes lines 0..K-1, seals and
// replicates a segment, checkpoints extra unsealed lines, and steps down.
// Leader B starts with a completely empty local batch directory, fetches the
// input file and replicated segment, rewinds checkpoint_offset to the segment
// length sum, resumes from line K with zero duplicate execution of lines
// 0..K-1, produces the exact same output and error files line-for-line as a
// single-member run, and clears ResultSegments on completion.
func TestLeaderFailoverResumesFromReplicatedSegmentsWithoutReRunningLines(t *testing.T) {
	replicas := newFakeReplicas()
	repo := newMemRepo()
	clock := newFakeClock()

	// Deterministic handler: c1 and c4 return 400 errors; others return 200.
	handle := func(gate chan struct{}) func(context.Context, Owner, string, []byte) Reply {
		return func(ctx context.Context, _ Owner, _ string, body []byte) Reply {
			var doc struct {
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			_ = json.Unmarshal(body, &doc)
			q := ""
			if len(doc.Messages) > 0 {
				q = doc.Messages[0].Content
			}
			if gate != nil && q == "q3" {
				// Pause after c0..c2 have completed so leader A seals segment 0
				// and we can transfer leadership cleanly before c3 finishes.
				select {
				case <-gate:
				case <-ctx.Done():
					return Reply{Err: ctx.Err()}
				}
			}
			if q == "q1" || q == "q4" {
				return Reply{Status: 400, RequestID: "req-" + q, Body: []byte(`{"error":{"message":"bad ` + q + `"}}`)}
			}
			return Reply{Status: 200, RequestID: "req-" + q, Body: []byte(`{"answer":"` + q + `"}`)}
		}
	}

	// First run a single-member baseline for exact line-by-line comparison.
	baseline := newRig(t, Config{PerBatch: 1}, handle(nil))
	baseline.start()
	baseBatch := baseline.batchOf(6)
	baseDone := baseline.await(baseBatch.ID, StatusCompleted)
	baseOutPath, _ := baseline.svc.filePath(baseDone.OutputFileID)
	baseErrPath, _ := baseline.svc.filePath(baseDone.ErrorFileID)
	wantOut := readResultLines(t, baseOutPath)
	wantErr := readResultLines(t, baseErrPath)

	// Now run Leader A on a cluster with a small SegmentBytes threshold so
	// lines c0..c2 seal at least one segment.
	dirA := t.TempDir()
	gateA := make(chan struct{})
	sendA := &fakeSender{handle: handle(gateA)}
	cfgA := Config{
		Dir:            dirA,
		PerBatch:       1,
		Clock:          clock,
		Jitter:         func(d time.Duration) time.Duration { return d },
		FilesElsewhere: true,
		Materials:      memberdata.NewMaterials(replicas),
		SegmentBytes:   250, // c0+c1 (~330B) seal segment 0; c2 (~165B) stays unsealed at checkpoint
		SegmentEvery:   60 * time.Second,
	}
	svcA := New(repo, sendA, cfgA)
	ctxA, cancelA := context.WithCancel(context.Background())
	if err := svcA.Start(ctxA); err != nil {
		t.Fatal(err)
	}
	f, err := svcA.Upload(t.Context(), testOwner, "in.jsonl", strings.NewReader(inputLines(6)))
	if err != nil {
		t.Fatal(err)
	}
	b, err := svcA.CreateBatch(testOwner, CreateRequest{InputFileID: f.ID, Endpoint: EndpointChat, CompletionWindow: "24h"})
	if err != nil {
		t.Fatal(err)
	}

	// Wait until c0, c1, c2 are done (c3 blocked on gateA) and at least 1
	// segment is committed to repo.
	var mid Batch
	eventually(t, "leader A replicates segment 0 and reaches c3", func() bool {
		mid, _ = repo.GetBatch(b.TenantID, b.ID)
		return len(mid.ResultSegments) >= 1 && sendA.sent() >= 4
	})
	// Stop leader A (simulating failover/crash after segment 0 is replicated
	// and c2 is locally checkpointed beyond segment 0).
	cancelA()
	svcA.Wait()

	afterA, _ := repo.GetBatch(b.TenantID, b.ID)
	replicatedOffset := ReplicatedBytes(afterA.ResultSegments)
	if replicatedOffset <= 0 {
		t.Fatalf("no replicated segments before failover: %+v", afterA)
	}
	if afterA.CheckpointOffset <= replicatedOffset {
		t.Fatalf("expected checkpoint_offset (%d) > replicated (%d) before failover so rewind is exercised", afterA.CheckpointOffset, replicatedOffset)
	}

	// Leader B starts with a FRESH EMPTY directory (no input file, no .results!).
	dirB := t.TempDir()
	if names, _ := readDirNames(dirB); len(names) != 0 {
		t.Fatalf("leader B dir not empty: %v", names)
	}
	sendB := &fakeSender{handle: handle(nil)}
	cfgB := cfgA
	cfgB.Dir = dirB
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
	eventually(t, "leader B completes batch", func() bool {
		done, _ = repo.GetBatch(b.TenantID, b.ID)
		return done.Status == StatusCompleted
	})

	// Lines covered by replicated segments (at least c0 and c1) must NOT be
	// re-executed by leader B!
	for _, covered := range []string{"q0", "q1"} {
		for body, n := range sendB.callCounts() {
			if strings.Contains(body, `"`+covered+`"`) && n > 0 {
				t.Fatalf("leader B re-executed already-replicated request %s (%d times)", covered, n)
			}
		}
	}
	// Verify checkpoint_offset was synced to replicatedOffset before leader B dispatched.
	repo.mu.Lock()
	saves := slices.Clone(repo.saves[b.ID])
	repo.mu.Unlock()
	if !slices.ContainsFunc(saves, func(p Progress) bool { return p.Offset == replicatedOffset }) {
		t.Fatalf("leader B did not sync checkpoint_offset to replicated=%d; saves=%+v", replicatedOffset, saves)
	}
	// ResultSegments must be cleared on Finish (ADR 0120 decision 1.6).
	if len(done.ResultSegments) != 0 {
		t.Fatalf("ResultSegments after finish = %+v, want empty", done.ResultSegments)
	}
	if done.Completed != 4 || done.Failed != 2 || done.OutputFileID == "" || done.ErrorFileID == "" {
		t.Fatalf("done = %+v", done)
	}
	// Output and error files must match single-member execution line-for-line
	// (ignoring batch-specific batch_req_ IDs, which depend on batch.ID).
	outPathB, _ := svcB.filePath(done.OutputFileID)
	errPathB, _ := svcB.filePath(done.ErrorFileID)
	gotOut := readResultLines(t, outPathB)
	gotErr := readResultLines(t, errPathB)
	compareResultsByCustomID(t, "output", gotOut, wantOut)
	compareResultsByCustomID(t, "error", gotErr, wantErr)
}

func compareResultsByCustomID(t *testing.T, label string, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s count = %d, want %d", label, len(got), len(want))
	}
	for cid, wantRaw := range want {
		gotRaw, ok := got[cid]
		if !ok {
			t.Fatalf("%s missing custom_id %s", label, cid)
		}
		var g, w resultLine
		if err := json.Unmarshal([]byte(gotRaw), &g); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(wantRaw), &w); err != nil {
			t.Fatal(err)
		}
		// ID is derived from batchID+customID, so compare everything else.
		g.ID, w.ID = "", ""
		gb, _ := json.Marshal(g)
		wb, _ := json.Marshal(w)
		if string(gb) != string(wb) {
			t.Fatalf("%s[%s] =\n %s\nwant\n %s", label, cid, gb, wb)
		}
	}
}

// ADR 0120 decision 1.4: a segment is also sealed by time (SegmentEvery) when
// new results arrived since the last segment, even below SegmentBytes.
func TestSegmentSealedOnTimeThreshold(t *testing.T) {
	replicas := newFakeReplicas()
	gate := make(chan struct{})
	r := newRig(t, Config{
		PerBatch:       1,
		FilesElsewhere: true,
		Materials:      memberdata.NewMaterials(replicas),
		SegmentBytes:   8 << 20, // never hit by size
		SegmentEvery:   60 * time.Second,
	}, func(ctx context.Context, _ Owner, _ string, body []byte) Reply {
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
	// Wait until q0 finished and q1 is in flight, and sealLoop armed its 60s timer.
	eventually(t, "q1 in flight and timer armed", func() bool {
		return r.send.sent() == 2 && slices.Contains(r.clock.delaysSeen(), 60*time.Second)
	})
	// Advance clock by 60s: q0 must be sealed into segment 0.
	r.clock.Advance(60 * time.Second)
	eventually(t, "segment 0 committed on time trigger", func() bool {
		got, _ := r.repo.GetBatch(b.TenantID, b.ID)
		return len(got.ResultSegments) == 1
	})
	close(gate)
	done := r.await(b.ID, StatusCompleted)
	stop()
	if len(done.ResultSegments) != 0 || done.Completed != 2 {
		t.Fatalf("done = %+v", done)
	}
}

// ADR 0120 decision 1.4: restarting on the SAME cluster member keeps the local
// partial file and resumes from checkpoint_offset (preserving unsealed lines
// beyond the last replicated segment, losing at most one 5s checkpoint).
func TestSameMemberRestartResumesFromCheckpointOffsetBeyondLastSegment(t *testing.T) {
	replicas := newFakeReplicas()
	gate := make(chan struct{})
	r := newRig(t, Config{
		PerBatch:       1,
		FilesElsewhere: true,
		Materials:      memberdata.NewMaterials(replicas),
		SegmentBytes:   250, // q0+q1 (290B) seal segment 0; q2 (145B) stays unsealed at checkpoint
		SegmentEvery:   60 * time.Second,
	}, func(ctx context.Context, _ Owner, _ string, body []byte) Reply {
		if strings.Contains(string(body), `"q3"`) {
			select {
			case <-gate:
			case <-ctx.Done():
				return Reply{Err: ctx.Err()}
			}
		}
		return okReply(`{"ok":true}`)
	})
	stop := r.start()
	b := r.batchOf(5)
	eventually(t, "q3 blocked and segment 0 committed", func() bool {
		got, _ := r.repo.GetBatch(b.TenantID, b.ID)
		return r.send.sent() == 4 && len(got.ResultSegments) == 1
	})
	// Stop on member A: final checkpoint persists q0..q2 locally while only
	// q0..q1 are in segment 0.
	stop()
	mid, _ := r.repo.GetBatch(b.TenantID, b.ID)
	if mid.Completed != 3 || mid.CheckpointOffset <= ReplicatedBytes(mid.ResultSegments) {
		t.Fatalf("expected unsealed local checkpoint beyond replicated segment: mid=%+v replicated=%d", mid, ReplicatedBytes(mid.ResultSegments))
	}

	// Restart on the SAME member (same r.cfg.Dir!) with a fresh sender to count calls.
	send2 := &fakeSender{handle: echo}
	r.svc = New(r.repo, send2, r.cfg)
	stop2 := r.start()
	done := r.await(b.ID, StatusCompleted)
	stop2()
	// Only q3 and q4 should be sent by the restarted same member!
	if send2.sent() != 2 {
		t.Fatalf("same-member restart sent %d requests, want 2 (q3, q4); calls=%v", send2.sent(), send2.callCounts())
	}
	if done.Completed != 5 || len(done.ResultSegments) != 0 {
		t.Fatalf("done = %+v", done)
	}
}

// ADR 0120 decision 1.4: a single server never segments or calls Materials.
func TestSingleServerDoesNotSegment(t *testing.T) {
	r := newRig(t, Config{
		PerBatch:     1,
		SegmentBytes: 10,
		SegmentEvery: time.Millisecond,
	}, echo)
	r.start()
	b := r.batchOf(5)
	done := r.await(b.ID, StatusCompleted)
	if done.Completed != 5 || len(done.ResultSegments) != 0 {
		t.Fatalf("done = %+v", done)
	}
}

// ADR 0120 decision 1.5: when sealed segments awaiting a majority hold exceed
// MaxLagSegments (or MaxLagBytes), dispatch pauses with
// results_replication_lagging and resumes only once lag drops back to half.
func TestLaggingReplicationPausesAndResumesAtHalf(t *testing.T) {
	replicas := newControlledReplicas()
	var mu sync.Mutex
	sentCount := 0
	r := newRig(t, Config{
		PerBatch:       1,
		FilesElsewhere: true,
		Materials:      memberdata.NewMaterials(replicas),
		SegmentBytes:   50, // every line (~100 bytes) seals a segment
		SegmentEvery:   60 * time.Second,
		MaxLagSegments: 4,
		MaxLagBytes:    64 << 20,
	}, func(_ context.Context, _ Owner, _ string, _ []byte) Reply {
		mu.Lock()
		sentCount++
		mu.Unlock()
		return okReply(`{"ok":true}`)
	})
	// Upload input BEFORE gating Hold so upload succeeds.
	f, err := r.svc.Upload(t.Context(), testOwner, "in.jsonl", strings.NewReader(inputLines(10)))
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.svc.CreateBatch(testOwner, CreateRequest{InputFileID: f.ID, Endpoint: EndpointChat, CompletionWindow: "24h"})
	if err != nil {
		t.Fatal(err)
	}
	replicas.setGated(true)
	stop := r.start()

	// Wait until 5 segments are sealed (> MaxLagSegments=4) and batch carries
	// results_replication_lagging.
	eventually(t, "lag pause entered", func() bool {
		got, _ := r.repo.GetBatch(b.TenantID, b.ID)
		return got.ErrorCode == HeldResultsLagging
	})
	mu.Lock()
	pausedAt := sentCount
	mu.Unlock()
	if pausedAt != 5 {
		t.Fatalf("paused after %d requests, want 5 (> MaxLagSegments=4)", pausedAt)
	}

	// Drain 2 segments (5 -> 3 pending, still > MaxLagSegments/2 = 2): must STAY paused!
	for range 2 {
		<-replicas.holdEnter
		replicas.holdAllow <- struct{}{}
	}
	eventually(t, "2 segments committed", func() bool {
		got, _ := r.repo.GetBatch(b.TenantID, b.ID)
		return len(got.ResultSegments) == 2
	})
	time.Sleep(30 * time.Millisecond)
	mu.Lock()
	stillPausedAt := sentCount
	mu.Unlock()
	if stillPausedAt != pausedAt {
		t.Fatalf("resumed too early at 3 pending segments: sent %d (was %d)", stillPausedAt, pausedAt)
	}
	if got, _ := r.repo.GetBatch(b.TenantID, b.ID); got.ErrorCode != HeldResultsLagging {
		t.Fatalf("error_code cleared too early: %q", got.ErrorCode)
	}

	// Drain 1 more segment (3 -> 2 pending == MaxLagSegments/2): must RESUME and clear hold!
	<-replicas.holdEnter
	replicas.setGated(false)
	replicas.holdAllow <- struct{}{}

	done := r.await(b.ID, StatusCompleted)
	stop()
	if done.ErrorCode != "" || done.Completed != 10 || len(done.ResultSegments) != 0 {
		t.Fatalf("done = %+v", done)
	}
}
