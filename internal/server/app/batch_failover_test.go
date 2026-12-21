package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/batch"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// sharedTestHolder simulates majority-replicated batch-file material across
// two control-plane members backed by the same replicated store.
type sharedTestHolder struct {
	mu   sync.Mutex
	held map[string][]byte
}

func (h *sharedTestHolder) Hold(_ context.Context, digest, path string, size int64) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != digest || int64(len(raw)) != size {
		return errors.New("bytes do not match digest or size")
	}
	h.mu.Lock()
	if h.held == nil {
		h.held = map[string][]byte{}
	}
	h.held[digest] = raw
	h.mu.Unlock()
	return nil
}

func (h *sharedTestHolder) Keep(context.Context, string, string, int64) error {
	return errors.New("batch service does not call Keep")
}

func (h *sharedTestHolder) FetchPackage(context.Context, string) error {
	return errors.New("batch service does not call FetchPackage")
}

func (h *sharedTestHolder) Fetch(_ context.Context, digest string, size int64, path string) error {
	h.mu.Lock()
	raw, ok := h.held[digest]
	h.mu.Unlock()
	if !ok {
		return memberdata.ErrNotHeld
	}
	if int64(len(raw)) != size {
		return errors.New("size mismatch")
	}
	return os.WriteFile(path, raw, 0o640)
}

type funcBatchSender struct {
	fn    func(ctx context.Context, owner batch.Owner, path string, body []byte) batch.Reply
	mu    sync.Mutex
	calls map[string]int
}

func (s *funcBatchSender) Send(ctx context.Context, owner batch.Owner, path string, body []byte) batch.Reply {
	s.mu.Lock()
	if s.calls == nil {
		s.calls = map[string]int{}
	}
	s.calls[string(body)]++
	s.mu.Unlock()
	return s.fn(ctx, owner, path, body)
}

func (s *funcBatchSender) calledWith(substr string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for body, c := range s.calls {
		if strings.Contains(body, substr) {
			n += c
		}
	}
	return n
}

// GWKS-1138, ADR 0120 decisions 1.4–1.6 end-to-end over the real store and
// batchRepo (with tenantguard): leader A runs lines 0..2, seals segment 0,
// and steps down (cancelling its leadership term); leader B starts with an
// empty local batch directory on the same store, resumes from segment 0
// without re-running lines already in segment 0, finishes the batch, and
// clears result_segments.
func TestBatchFailoverOverStoreResumesFromReplicatedSegments(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	holder := &sharedTestHolder{}
	materials := memberdata.NewMaterials(holder)

	var input strings.Builder
	for i := range 6 {
		fmt.Fprintf(&input, `{"custom_id":"line-%d","method":"POST","url":"/v1/chat/completions","body":{"model":"m","messages":[{"role":"user","content":"p%d"}]}}`+"\n", i, i)
	}

	gate := make(chan struct{})
	handle := func(pauseOn string) func(context.Context, batch.Owner, string, []byte) batch.Reply {
		return func(ctx context.Context, _ batch.Owner, _ string, body []byte) batch.Reply {
			if pauseOn != "" && strings.Contains(string(body), `"`+pauseOn+`"`) {
				select {
				case <-gate:
				case <-ctx.Done():
					return batch.Reply{Err: ctx.Err()}
				}
			}
			if strings.Contains(string(body), `"p1"`) || strings.Contains(string(body), `"p4"`) {
				return batch.Reply{Status: 400, RequestID: "r-err", Body: []byte(`{"error":{"message":"bad"}}`)}
			}
			return batch.Reply{Status: 200, RequestID: "r-ok", Body: []byte(`{"ok":true}`)}
		}
	}

	// Leader A with its own leadership term store and local directory.
	termCtxA, cancelTermA := context.WithCancel(context.Background())
	termStoreA := st.WithTermContext(func() context.Context { return termCtxA })
	sendA := &funcBatchSender{fn: handle("p3")}
	svcA := batch.New(termStoreA.BatchRepo(), sendA, batch.Config{
		Dir:             t.TempDir(),
		PerBatch:        1,
		CheckpointEvery: 20 * time.Millisecond,
		RetryBase:       10 * time.Millisecond,
		RetryCap:        20 * time.Millisecond,
		FilesElsewhere:  true,
		Materials:       materials,
		SegmentBytes:    250,
		SegmentEvery:    60 * time.Second,
	})
	if err := svcA.Start(termCtxA); err != nil {
		t.Fatal(err)
	}
	owner := batch.Owner{TenantID: 1, UserID: 7}
	f, err := svcA.Upload(t.Context(), owner, "in.jsonl", strings.NewReader(input.String()))
	if err != nil {
		t.Fatal(err)
	}
	b, err := svcA.CreateBatch(owner, batch.CreateRequest{InputFileID: f.ID, Endpoint: batch.EndpointChat, CompletionWindow: "24h"})
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		cur, err := svcA.Batch(owner, b.ID)
		if err == nil && len(cur.ResultSegments) >= 1 && sendA.calledWith(`"p3"`) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("leader A did not replicate segment 0 in time (cur=%+v)", cur)
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Step down leader A.
	cancelTermA()
	svcA.Wait()

	// Leader B takes over with a fresh empty local batch directory.
	termCtxB, cancelTermB := context.WithCancel(context.Background())
	defer cancelTermB()
	termStoreB := st.WithTermContext(func() context.Context { return termCtxB })
	sendB := &funcBatchSender{fn: handle("")}
	dirB := t.TempDir()
	svcB := batch.New(termStoreB.BatchRepo(), sendB, batch.Config{
		Dir:             dirB,
		PerBatch:        1,
		CheckpointEvery: 20 * time.Millisecond,
		RetryBase:       10 * time.Millisecond,
		RetryCap:        20 * time.Millisecond,
		FilesElsewhere:  true,
		Materials:       materials,
		SegmentBytes:    250,
		SegmentEvery:    60 * time.Second,
	})
	if err := svcB.Start(termCtxB); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancelTermB()
		svcB.Wait()
	}()

	var done batch.Batch
	deadline = time.Now().Add(10 * time.Second)
	for {
		var err error
		done, err = svcB.Batch(owner, b.ID)
		if err == nil && done.Status == batch.StatusCompleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("leader B did not complete batch: %+v, err=%v", done, err)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Lines 0 and 1 were in segment 0 and must NOT be re-executed by Leader B.
	for _, covered := range []string{`"p0"`, `"p1"`} {
		if n := sendB.calledWith(covered); n != 0 {
			t.Fatalf("leader B re-executed %s %d times", covered, n)
		}
	}
	if done.Completed != 4 || done.Failed != 2 || len(done.ResultSegments) != 0 {
		t.Fatalf("done = %+v", done)
	}
	// Verify complete output and error files are readable via OpenBatchFile.
	for _, tc := range []struct {
		kind  string
		count int
	}{{"output", 4}, {"error", 2}} {
		_, fh, err := svcB.OpenBatchFile(t.Context(), owner, b.ID, tc.kind)
		if err != nil {
			t.Fatalf("OpenBatchFile(%s): %v", tc.kind, err)
		}
		dec := json.NewDecoder(fh)
		lines := 0
		for dec.More() {
			var obj map[string]any
			if err := dec.Decode(&obj); err != nil {
				_ = fh.Close()
				t.Fatalf("decode %s line: %v", tc.kind, err)
			}
			lines++
		}
		_ = fh.Close()
		if lines != tc.count {
			t.Fatalf("%s file has %d lines, want %d", tc.kind, lines, tc.count)
		}
	}
}
