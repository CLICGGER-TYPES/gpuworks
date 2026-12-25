package batch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// fakeReplicas stands for the other members of a control-plane cluster: what
// a Hold copied is held by them, and a Fetch answers it. Each method fails
// with its injected error first, as a member that does not answer, a hold
// short of a majority or a holder with other bytes does.
type fakeReplicas struct {
	mu      sync.Mutex
	held    map[string][]byte
	holds   []string
	fetches []string
	// holdErrs are returned by the next Holds, one each.
	holdErrs []error
	// fetchErr is returned by every Fetch while set.
	fetchErr error
	// fetchBytes, when set, is what a Fetch writes instead of the held bytes.
	fetchBytes []byte
	// holdStarted is closed by a Hold that blocks until its context ends.
	block       bool
	holdStarted chan struct{}
}

func newFakeReplicas() *fakeReplicas {
	return &fakeReplicas{held: map[string][]byte{}, holdStarted: make(chan struct{})}
}

func (f *fakeReplicas) Hold(ctx context.Context, digest, path string, size int64) error {
	f.mu.Lock()
	f.holds = append(f.holds, digest)
	block := f.block
	var err error
	if len(f.holdErrs) > 0 {
		err, f.holdErrs = f.holdErrs[0], f.holdErrs[1:]
	}
	f.mu.Unlock()
	if block {
		close(f.holdStarted)
		<-ctx.Done()
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != digest || int64(len(raw)) != size {
		return errors.New("the bytes at the path are not the digest's")
	}
	f.mu.Lock()
	f.held[digest] = raw
	f.mu.Unlock()
	return nil
}

// Keep and FetchPackage are not the batch service's: it puts its files and
// fetches no package. Either call fails the test's expectations loudly.
func (f *fakeReplicas) Keep(context.Context, string, string, int64) error {
	return errors.New("the batch service keeps no file")
}

func (f *fakeReplicas) FetchPackage(context.Context, string) error {
	return errors.New("the batch service fetches no package")
}

func (f *fakeReplicas) Fetch(_ context.Context, digest string, size int64, path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetches = append(f.fetches, digest)
	if f.fetchErr != nil {
		return f.fetchErr
	}
	raw, ok := f.held[digest]
	if !ok {
		return ErrNotHeld
	}
	if f.fetchBytes != nil {
		raw = f.fetchBytes
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != digest || int64(len(raw)) != size {
		return errors.New("the member answered with other bytes")
	}
	return os.WriteFile(path, raw, 0o640)
}

func (f *fakeReplicas) holdCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.holds)
}

func digestOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// ADR 0120 decision 1.1: an upload's row is committed only once a majority of
// the members holds its bytes, with the digest of its content. When they do
// not, the upload is refused with BATCH_FILE_NOT_REPLICATED, a retryable
// 503, and leaves neither a row nor bytes behind; a client that goes away
// stops it the same way.
func TestAnUploadIsCommittedOnlyOnceAMajorityHoldsIt(t *testing.T) {
	replicas := newFakeReplicas()
	r := newRig(t, Config{Materials: memberdata.NewMaterials(replicas)}, echo)
	content := inputLines(2)
	f, err := r.svc.Upload(t.Context(), testOwner, "in.jsonl", strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	if f.SHA256 != digestOf(content) || replicas.holdCount() != 1 || string(replicas.held[f.SHA256]) != content {
		t.Fatalf("committed file = %+v, holds %v", f, replicas.holds)
	}
	if row, err := r.repo.GetFile(testOwner.TenantID, f.ID); err != nil || row.SHA256 != f.SHA256 {
		t.Fatalf("row = %+v, %v", row, err)
	}

	replicas.holdErrs = []error{errors.New("1 of 3 members hold the file, 2 needed")}
	_, err = r.svc.Upload(t.Context(), testOwner, "in.jsonl", strings.NewReader(inputLines(3)))
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.Status != 503 || refusal.Code != messages.ErrorBatchFileNotReplicated {
		t.Fatalf("upload without a majority = %v", err)
	}
	if files, _ := r.repo.ListFiles(Owner{All: true}, "", "", 10); len(files) != 1 {
		t.Fatalf("rows after a refused upload = %d, want 1", len(files))
	}
	if names, _ := readDirNames(r.cfg.Dir); len(names) != 1 || names[0] != f.ID {
		t.Fatalf("files on disk after a refused upload = %v", names)
	}

	// The client goes away while the copy runs: nothing is committed.
	replicas.block = true
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-replicas.holdStarted
		cancel()
	}()
	if _, err := r.svc.Upload(ctx, testOwner, "in.jsonl", strings.NewReader(inputLines(4))); !errors.Is(err, context.Canceled) {
		t.Fatalf("upload whose client went away = %v", err)
	}
	if files, _ := r.repo.ListFiles(Owner{All: true}, "", "", 10); len(files) != 1 {
		t.Fatalf("rows after an abandoned upload = %d, want 1", len(files))
	}
}

// ADR 0120 decision 1.1: the time an upload waits for a majority grows with
// its size, a second per MiB, at least a minute.
func TestTheHoldBudgetGrowsWithTheFileSize(t *testing.T) {
	for size, want := range map[int64]time.Duration{0: time.Minute, 1 << 20: time.Minute, 60 << 20: time.Minute, 200 << 20: 200 * time.Second} {
		if got := HoldBudget(size); got != want {
			t.Errorf("HoldBudget(%d) = %v, want %v", size, got, want)
		}
	}
}

// ADR 0120 decision 1.3: a member asked for a file it does not have fetches
// it from a member that holds it. A file no member is known to hold (written
// before digests were recorded) is BATCH_FILE_LOST, 404; one whose holders do
// not answer, give no verdict or refuse the read is
// BATCH_FILE_MEMBER_UNAVAILABLE, a retryable 503 that counts the members
// tried; neither leaves a file behind. Other bytes than the
// digest's are never served.
func TestAMemberServesAFileFromTheMemberThatHoldsIt(t *testing.T) {
	replicas := newFakeReplicas()
	r := newRig(t, Config{Materials: memberdata.NewMaterials(replicas), FilesElsewhere: true}, echo)
	content := inputLines(2)
	f, err := r.svc.Upload(t.Context(), testOwner, "in.jsonl", strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	path, _ := r.svc.filePath(f.ID)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	_, fh, err := r.svc.OpenFile(t.Context(), testOwner, f.ID)
	if err != nil {
		t.Fatalf("open a file another member holds: %v", err)
	}
	raw := make([]byte, len(content)+1)
	n, _ := fh.Read(raw)
	_ = fh.Close()
	if string(raw[:n]) != content {
		t.Fatalf("served %q", raw[:n])
	}

	refuse := func(what, code string, status int) {
		t.Helper()
		_ = os.Remove(path)
		_, fh, err := r.svc.OpenFile(t.Context(), testOwner, f.ID)
		var refusal *Error
		if !errors.As(err, &refusal) || refusal.Code != code || refusal.Status != status || refusal.Params["file_id"] != f.ID ||
			(code == messages.ErrorBatchFileMemberUnavailable && refusal.Params["members_tried"] != 2) {
			if fh != nil {
				_ = fh.Close()
			}
			t.Fatalf("%s = %v, want %d %s", what, err, status, code)
		}
		if names, _ := readDirNames(r.cfg.Dir); len(names) != 0 {
			t.Fatalf("%s left files: %v", what, names)
		}
	}
	// Both other members hold the bytes and neither answers: the bytes are
	// not lost, the read can be retried.
	replicas.fetchErr = &NotHeldError{Tried: 2, Err: errors.New("2 holders did not answer")}
	refuse("open with every holder silent", messages.ErrorBatchFileMemberUnavailable, 503)
	// Holders that are closed for now, or that refuse this member the read,
	// leave the file not here the same way (ADR 0148 decision 8).
	replicas.fetchErr = &memberdata.NoVerdictError{Answers: 1, Tried: 2}
	refuse("open while a holder gives no verdict", messages.ErrorBatchFileMemberUnavailable, 503)
	replicas.fetchErr = &memberdata.ReadForbiddenError{Refused: 2, Tried: 2}
	refuse("open every holder refuses", messages.ErrorBatchFileMemberUnavailable, 503)
	replicas.fetchErr = nil
	replicas.fetchBytes = []byte(inputLines(1))
	_ = os.Remove(path)
	if _, _, err := r.svc.OpenFile(t.Context(), testOwner, f.ID); err == nil {
		t.Fatal("other bytes than the digest's were served")
	}
	replicas.fetchBytes = nil
	legacy := f
	legacy.SHA256 = ""
	if err := r.repo.CreateFile(legacy); err != nil {
		t.Fatal(err)
	}
	refuse("open a file nobody is known to hold", messages.ErrorBatchFileLost, 404)
}

// ADR 0120 decision 1.3: an executor without the input file fetches it and
// runs the batch; only when no reachable member holds it is the batch held
// with input_file_not_on_member, and it runs once a member holds it again.
func TestAnExecutorFetchesTheInputFileBeforeItHoldsTheBatch(t *testing.T) {
	replicas := newFakeReplicas()
	r := newRig(t, Config{Materials: memberdata.NewMaterials(replicas), FilesElsewhere: true}, echo)
	content := inputLines(2)
	f, err := r.svc.Upload(t.Context(), testOwner, "in.jsonl", strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	path, _ := r.svc.filePath(f.ID)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	b, err := r.svc.CreateBatch(testOwner, CreateRequest{InputFileID: f.ID, Endpoint: EndpointChat, CompletionWindow: "24h"})
	if err != nil {
		t.Fatal(err)
	}
	replicas.fetchErr = ErrNotHeld
	stop := r.start()
	eventually(t, "the hold", func() bool {
		got, _ := r.repo.GetBatch(b.TenantID, b.ID)
		return got.ErrorCode == HeldInputNotHere
	})
	stop()
	if r.send.sent() != 0 {
		t.Fatalf("a held batch sent %d requests", r.send.sent())
	}
	replicas.fetchErr = nil
	r.restart()
	r.start()
	done := r.await(b.ID, StatusCompleted)
	if done.ErrorCode != "" || done.Completed != 2 {
		t.Fatalf("batch after its input was fetched = %+v", done)
	}
}

// ADR 0120 decision 1.6: a batch's output and error files are recorded with
// the digest of their bytes once a majority holds them; a hold that fails is
// tried again, and the batch stays unfinished until it succeeds.
func TestTheResultFilesAreRecordedOnceAMajorityHoldsThem(t *testing.T) {
	replicas := newFakeReplicas()
	half := func(_ context.Context, _ Owner, _ string, body []byte) Reply {
		if strings.Contains(string(body), `"n":1`) {
			return Reply{Status: 400, Body: []byte(`{"error":{"message":"bad"}}`)}
		}
		return okReply(`{"ok":true}`)
	}
	r := newRig(t, Config{Materials: memberdata.NewMaterials(replicas)}, half)
	content := inputLinesWithN(2)
	b := r.batchFrom(content)
	// The executor starts after the upload's hold, so the next hold is its
	// first: the output file's.
	replicas.holdErrs = []error{errors.New("1 of 3 members hold the file, 2 needed")}
	r.start()
	// The clock moves only once the retry is armed: time that passes while
	// requests run seals partial-result segments, which are held too.
	eventually(t, "the wait after the failed hold", func() bool {
		return slices.Contains(r.clock.delaysSeen(), outputHoldRetry)
	})
	if got, err := r.repo.GetBatch(b.TenantID, b.ID); err != nil || Terminal(got.Status) {
		t.Fatalf("batch whose result file no majority holds = %+v, %v", got, err)
	}
	r.clock.Advance(outputHoldRetry)
	done := r.await(b.ID, StatusCompleted)
	if done.OutputFileID == "" || done.ErrorFileID == "" {
		t.Fatalf("finished batch = %+v", done)
	}
	var digests []string
	for _, id := range []string{done.OutputFileID, done.ErrorFileID} {
		row, err := r.repo.GetFile(done.TenantID, id)
		if err != nil {
			t.Fatal(err)
		}
		path, _ := r.svc.filePath(id)
		raw, err := os.ReadFile(path)
		if err != nil || row.SHA256 != digestOf(string(raw)) || string(replicas.held[row.SHA256]) != string(raw) {
			t.Fatalf("result file %s = %+v, held %t, %v", id, row, replicas.held[row.SHA256] != nil, err)
		}
		digests = append(digests, row.SHA256)
	}
	// The input once, the output twice (the first failed), the error file once.
	want := []string{digestOf(content), digests[0], digests[0], digests[1]}
	if !slices.Equal(replicas.holds, want) {
		t.Fatalf("holds = %v, want %v", replicas.holds, want)
	}
}

// inputLinesWithN is n chat requests whose bodies carry their index as "n".
func inputLinesWithN(n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(`{"custom_id":"r` + string(rune('0'+i)) + `","method":"POST","url":"/v1/chat/completions","body":{"model":"m","n":` + string(rune('0'+i)) + `}}` + "\n")
	}
	return b.String()
}
