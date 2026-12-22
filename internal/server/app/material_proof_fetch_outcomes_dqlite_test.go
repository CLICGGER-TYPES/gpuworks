//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// GWKS-941. A holder's answer is classified by its status and code, and a
// fetch nothing served has the outcome decision 8 orders: no verdict when a
// holder gave none or holders disagree, then a coded refusal, then not
// held. A fetch with no verdict leaves the proof unanswered; a refusal and
// not held leave it not ready (ADR 0148 decision 8).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialProofFetchOutcomesFollowDecisionEight ./internal/server/app
func TestMaterialProofFetchOutcomesFollowDecisionEight(t *testing.T) {
	status := func(code int, header http.Header) error {
		response := &http.Response{StatusCode: code, Header: header}
		if response.Header == nil {
			response.Header = http.Header{}
		}
		return newMaterialReceiverStatus(response, "remote material read did not return the bytes")
	}
	for name, tc := range map[string]struct {
		err  error
		want materialHolderAnswer
	}{
		"503 labelled":          {status(http.StatusServiceUnavailable, http.Header{materialRefusalHeader: {materialRefusalInterrupted}}), answerNoVerdict},
		"503 unlabelled":        {status(http.StatusServiceUnavailable, nil), answerNoVerdict},
		"429":                   {status(http.StatusTooManyRequests, nil), answerNoVerdict},
		"403 read forbidden":    {status(http.StatusForbidden, http.Header{materialManifestRefusalHeader: {messages.ErrorMaterialReadForbidden}}), answerForbidden},
		"403 without the code":  {status(http.StatusForbidden, nil), answerUnreachable},
		"403 another code":      {status(http.StatusForbidden, http.Header{materialManifestRefusalHeader: {messages.ErrorMaterialTransferForbidden}}), answerUnreachable},
		"404":                   {status(http.StatusNotFound, nil), answerNotHeld},
		"500":                   {status(http.StatusInternalServerError, nil), answerUnreachable},
		"no connection":         {errors.New("dial tcp: connection refused"), answerUnreachable},
		"a wrapped 503 answer":  {fmt.Errorf("read: %w", status(http.StatusServiceUnavailable, nil)), answerNoVerdict},
		"a wrapped coded 403":   {fmt.Errorf("read: %w", status(http.StatusForbidden, http.Header{materialManifestRefusalHeader: {messages.ErrorMaterialReadForbidden}})), answerForbidden},
		"a wrapped 404 answer ": {fmt.Errorf("read: %w", status(http.StatusNotFound, nil)), answerNotHeld},
	} {
		if got := materialHolderAnswerOf(tc.err); got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}

	noVerdict := func(err error) bool { var e *memberdata.NoVerdictError; return errors.As(err, &e) }
	forbidden := func(err error) bool { var e *memberdata.ReadForbiddenError; return errors.As(err, &e) }
	notHeld := func(err error) bool {
		return errors.Is(err, errMaterialNotHeld) && !noVerdict(err) && !forbidden(err)
	}
	for name, tc := range map[string]struct {
		answers []materialHolderAnswer
		is      func(error) bool
	}{
		"every holder 503":          {[]materialHolderAnswer{answerNoVerdict, answerNoVerdict}, noVerdict},
		"a 503 and an unreachable":  {[]materialHolderAnswer{answerNoVerdict, answerUnreachable}, noVerdict},
		"a 503 and a coded refusal": {[]materialHolderAnswer{answerForbidden, answerNoVerdict}, noVerdict},
		"a coded refusal and a 404": {[]materialHolderAnswer{answerForbidden, answerNotHeld}, noVerdict},
		"coded refusals only":       {[]materialHolderAnswer{answerForbidden, answerForbidden}, forbidden},
		"a refusal, an unreachable": {[]materialHolderAnswer{answerForbidden, answerUnreachable}, forbidden},
		"every holder unreachable":  {[]materialHolderAnswer{answerUnreachable, answerUnreachable}, notHeld},
		"404 and unreachable":       {[]materialHolderAnswer{answerNotHeld, answerUnreachable}, notHeld},
		"no holder to ask":          {nil, notHeld},
	} {
		tried := make([]string, len(tc.answers))
		err := materialFetchOutcome(tc.answers, tried)
		if !tc.is(err) {
			t.Errorf("%s: %T %v", name, err, err)
		}
		// Each outcome, as memberdata reports it, counts the members asked,
		// and only not held is a fetch no member could serve.
		reported := materialFetchError(err)
		if memberdata.FetchTried(reported) != len(tried) || !memberdata.FetchFailed(reported) ||
			errors.Is(reported, memberdata.ErrNotHeld) != notHeld(err) || errors.Is(err, errMaterialNotHeld) != notHeld(err) {
			t.Errorf("%s: reported %T %v, tried %d of %d", name, reported, reported, memberdata.FetchTried(reported), len(tried))
		}
	}

	// What the proof makes of each, wrapped as the verifier wraps it.
	for name, tc := range map[string]struct {
		fetchErr   error
		unanswered bool
	}{
		"no verdict":    {materialFetchOutcome([]materialHolderAnswer{answerNoVerdict}, nil), true},
		"read refused":  {materialFetchOutcome([]materialHolderAnswer{answerForbidden}, nil), false},
		"not held":      {materialFetchOutcome([]materialHolderAnswer{answerNotHeld}, nil), false},
		"none answered": {materialFetchOutcome(nil, nil), false},
	} {
		cause := &materialOfSource{Source: 2, Err: fmt.Errorf("%w (fetching it from the members that hold it: %w)", errMaterialNeverReceived, fmt.Errorf("material manifest x: %w", tc.fetchErr))}
		ready, err := materialReadinessFailure(t.Context(), cause)
		if ready || (err != nil) != tc.unanswered || (tc.unanswered && !errors.Is(err, context.DeadlineExceeded)) {
			t.Errorf("%s: ready=%t err=%v, want unanswered %t", name, ready, err, tc.unanswered)
		}
	}
}

// candidateProofRun is one proof of the fixture's first member: whether it
// was ready, its metrics, the failed step's cause and its error.
type candidateProofRun struct {
	ready   bool
	metrics CandidateProofMetrics
	cause   error
	err     error
}

func (f *candidateGrantFixture) proveFirst(ctx context.Context) candidateProofRun {
	recorder := &candidateProofRecorder{}
	proofCtx := context.WithValue(ctx, candidateProofMetricsKey{}, recorder)
	ready, err := checkJoinedStoreMaterialReadiness(proofCtx, f.stores[0], f.bundles[0], f.databases[0].ID, Config{DataDir: filepath.Dir(f.receivers[0].Root())})
	_, cause := recorder.Failure()
	return candidateProofRun{ready: ready, metrics: recorder.Snapshot(), cause: cause, err: err}
}

func (f *candidateGrantFixture) setIntercept(intercept func(index int, w http.ResponseWriter, r *http.Request) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.intercept = intercept
}

// GWKS-941. Over real members: every holder answering 503, or every body
// breaking off, leaves the proof unanswered with no copy written, which a
// joining member waits on; coded refusals leave it not ready; a refusal and
// a not held together are no verdict; different bytes at a consumer path
// are installed_paths' to judge, not the fetch's; and an install that fails
// for another reason is done by the next proof, which then is ready (ADR
// 0148 decision 8).
//
//	go test -tags dqlite,linux -count=1 -run TestNativeAProofFetchAnswersByOutcome ./internal/server/app
func TestNativeAProofFetchAnswersByOutcome(t *testing.T) {
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	receiver := f.receivers[0]
	data := filepath.Dir(receiver.Root())
	if run := f.proveFirst(ctx); !run.ready || run.err != nil {
		t.Fatalf("baseline proof: %+v", run)
	}
	lacked := f.pointers[1]
	copyPath := filepath.Join(receiver.Root(), lacked.Digest[:2], lacked.Digest)
	lack := func() {
		t.Helper()
		if err := f.stores[0].ForgetLocalMaterialCopies(ctx, receiver.MemberID(), []string{lacked.Digest}); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(copyPath); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	answer := func(write func(index int, w http.ResponseWriter, r *http.Request)) {
		f.setIntercept(func(index int, w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodGet || r.URL.Path != materialReplicaPath+"/"+lacked.Digest {
				return false
			}
			write(index, w, r)
			return true
		})
	}
	unanswered := func(name string) {
		t.Helper()
		run := f.proveFirst(ctx)
		if run.ready || !errors.Is(run.err, context.DeadlineExceeded) || run.metrics.FailureStage != string(proofStageReceivedManifest) {
			t.Fatalf("%s: %+v, want unanswered at received_manifest", name, run)
		}
		if !joinMaterialsPending(proofStageReceivedManifest, run.cause, run.err) {
			t.Fatalf("%s: a joiner would take it as an answer: %v", name, run.cause)
		}
		if _, err := os.Lstat(copyPath); !os.IsNotExist(err) {
			t.Fatalf("%s: a fetch that did not serve left a copy: %v", name, err)
		}
	}
	notReady := func(name string, is func(error) bool) {
		t.Helper()
		run := f.proveFirst(ctx)
		if run.ready || run.err != nil || run.metrics.FailureStage != string(proofStageReceivedManifest) || !is(run.cause) {
			t.Fatalf("%s: %+v, want not ready at received_manifest", name, run)
		}
	}
	recovered := func(name string) {
		t.Helper()
		f.setIntercept(nil)
		if run := f.proveFirst(ctx); !run.ready || run.err != nil {
			t.Fatalf("after %s: %+v", name, run)
		}
	}

	lack()
	answer(func(_ int, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(materialRefusalHeader, materialRefusalInterrupted)
		http.Error(w, "material reads are not open yet", http.StatusServiceUnavailable)
	})
	unanswered("every holder answers 503")
	recovered("every holder answers 503")

	lack()
	answer(func(index int, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Gpuworks-Material-Member", fmt.Sprint(f.databases[index].ID))
		w.Header().Set("Content-Length", fmt.Sprint(lacked.Bytes))
		w.WriteHeader(http.StatusOK)
		raw, _ := os.ReadFile(filepath.Join(f.receivers[index].Root(), lacked.Digest[:2], lacked.Digest))
		_, _ = w.Write(raw[:len(raw)/2])
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		if hijacker, ok := w.(http.Hijacker); ok {
			if conn, _, err := hijacker.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	})
	unanswered("every body breaks off")
	recovered("every body breaks off")

	lack()
	answer(func(_ int, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(materialManifestRefusalHeader, messages.ErrorMaterialReadForbidden)
		http.Error(w, "material read forbidden", http.StatusForbidden)
	})
	notReady("every holder refuses", func(err error) bool { var e *memberdata.ReadForbiddenError; return errors.As(err, &e) })
	recovered("every holder refuses")

	lack()
	answer(func(index int, w http.ResponseWriter, r *http.Request) {
		if index == 1 {
			w.Header().Set(materialManifestRefusalHeader, messages.ErrorMaterialReadForbidden)
			http.Error(w, "material read forbidden", http.StatusForbidden)
			return
		}
		http.NotFound(w, r)
	})
	unanswered("a refusal next to a not held")
	recovered("a refusal next to a not held")

	// Different bytes at the consumer path of a file it fetches: the fetch
	// and the received manifest pass, and installed_paths judges.
	override := []byte("tiny agent override")
	overrideDigest := materialTestDigest(override)
	overrideCopy := filepath.Join(receiver.Root(), overrideDigest[:2], overrideDigest)
	installed := filepath.Join(data, "dl", "tiny-agent")
	if err := f.stores[0].ForgetLocalMaterialCopies(ctx, receiver.MemberID(), []string{overrideDigest}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(overrideCopy); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installed, []byte("an agent override of its own"), 0o600); err != nil {
		t.Fatal(err)
	}
	if run := f.proveFirst(ctx); run.ready || run.err != nil || run.metrics.FailureStage != string(proofStageInstalledPaths) {
		t.Fatalf("a conflict at a consumer path: %+v, want not ready at installed_paths", run)
	}
	if err := verifyMaterialFile(overrideCopy, overrideDigest, int64(len(override))); err != nil {
		t.Fatalf("the fetch did not keep the agent override's copy: %v", err)
	}
	if got, _ := os.ReadFile(installed); bytes.Equal(got, override) {
		t.Fatal("the proof replaced different bytes at a consumer path")
	}

	// An install that fails for another reason than a conflict is done by
	// the next proof, with nothing left to fetch. A regular file where the
	// consumer path's directory belongs fails the install for root as well
	// (ENOTDIR); a read-only directory would not.
	if err := os.Remove(installed); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(installed)
	aside := dir + ".aside"
	if err := os.Rename(dir, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	restore := func() error {
		if err := os.Remove(dir); err != nil {
			return err
		}
		return os.Rename(aside, dir)
	}
	t.Cleanup(func() {
		if _, err := os.Stat(aside); err == nil {
			_ = restore()
		}
	})
	if run := f.proveFirst(ctx); run.ready || run.metrics.FailureStage != string(proofStageInstalledPaths) {
		t.Fatalf("an install that failed: %+v, want not ready at installed_paths", run)
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if run := f.proveFirst(ctx); !run.ready || run.err != nil {
		t.Fatalf("the next proof did not install what the last one failed to: %+v", run)
	}
	if got, err := os.ReadFile(installed); err != nil || !bytes.Equal(got, override) {
		t.Fatalf("the agent override at its consumer path: %q %v", got, err)
	}
}

// GWKS-941. The whole fetch step has one deadline: two manifests the member
// lacks from holders that never answer end the proof within about one
// deadline, not one per copy, and unanswered (ADR 0148 decision 8).
//
//	go test -tags dqlite,linux -count=1 -run TestNativeAProofFetchStepHasOneDeadline ./internal/server/app
func TestNativeAProofFetchStepHasOneDeadline(t *testing.T) {
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	previous := materials.MaterialProofFetchTimeout
	materials.MaterialProofFetchTimeout = 3 * time.Second
	t.Cleanup(func() { materials.MaterialProofFetchTimeout = previous })
	receiver := f.receivers[0]
	baselineStarted := time.Now()
	if run := f.proveFirst(ctx); !run.ready || run.err != nil {
		t.Fatalf("baseline proof: %+v", run)
	}
	baseline := time.Since(baselineStarted)
	slow := map[string]bool{}
	for _, pointer := range f.pointers {
		slow[pointer.Digest] = true
		if err := f.stores[0].ForgetLocalMaterialCopies(ctx, receiver.MemberID(), []string{pointer.Digest}); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(receiver.Root(), pointer.Digest[:2], pointer.Digest)); err != nil {
			t.Fatal(err)
		}
	}
	f.setIntercept(func(_ int, w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || !slow[strings.TrimPrefix(r.URL.Path, materialReplicaPath+"/")] {
			return false
		}
		select {
		case <-r.Context().Done():
		case <-time.After(30 * time.Second):
		}
		_, _ = io.WriteString(w, "")
		return true
	})
	started := time.Now()
	run := f.proveFirst(ctx)
	took := time.Since(started)
	if run.ready || !errors.Is(run.err, context.DeadlineExceeded) || run.metrics.FailureStage != string(proofStageReceivedManifest) {
		t.Fatalf("slow holders: %+v, want unanswered at received_manifest", run)
	}
	// One deadline per copy would take two deadlines more than a proof
	// that fetches nothing.
	if limit := baseline + materials.MaterialProofFetchTimeout + 1500*time.Millisecond; took >= limit {
		t.Fatalf("the proof took %s with slow holders (%s without), over %s: more than one fetch deadline of %s", took, baseline, limit, materials.MaterialProofFetchTimeout)
	}
	f.setIntercept(nil)
	if run := f.proveFirst(ctx); !run.ready || run.err != nil {
		t.Fatalf("once the holders answer: %+v", run)
	}
}

// GWKS-941. A holder that serves the lacked manifest slowly, but within the
// step's one deadline, leaves time for the rest of the proof: in the same
// proof the remote quorum answers and the proof is ready, the whole proof
// inside one standard proof window (ADR 0148 decision 8, ADR 0109 decision
// 10). The holder's delay is what makes it slow; the test passes on the
// proof's answer, on the quorum having run and on the measured time, not on
// the delay.
//
//	go test -tags dqlite,linux -count=1 -run TestNativeAProofFetchSlowHolderLeavesTheQuorumItsWindow ./internal/server/app
func TestNativeAProofFetchSlowHolderLeavesTheQuorumItsWindow(t *testing.T) {
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	receiver := f.receivers[0]
	window := materialProofTimingFor(storagetier.Standard).Window()
	// Slow, but well inside the step's deadline.
	delay := materials.MaterialProofFetchTimeout / 2
	if run := f.proveFirst(ctx); !run.ready || run.err != nil {
		t.Fatalf("baseline proof: %+v", run)
	}
	lacked := f.pointers[1]
	if err := f.stores[0].ForgetLocalMaterialCopies(ctx, receiver.MemberID(), []string{lacked.Digest}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(receiver.Root(), lacked.Digest[:2], lacked.Digest)); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	asked := make(chan struct{})
	f.setIntercept(func(_ int, _ http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || r.URL.Path != materialReplicaPath+"/"+lacked.Digest {
			return false
		}
		once.Do(func() { close(asked) })
		select {
		case <-r.Context().Done():
			return true
		case <-time.After(delay):
		}
		// Then the holder's own route serves the bytes.
		return false
	})
	started := time.Now()
	run := f.proveFirst(ctx)
	took := time.Since(started)
	f.setIntercept(nil)
	select {
	case <-asked:
	default:
		t.Fatal("the proof did not ask a holder for the manifest it lacked")
	}
	if !run.ready || run.err != nil {
		t.Fatalf("a slow holder within the step's deadline: %+v, want ready", run)
	}
	if run.metrics.RemoteBatch.Calls == 0 {
		t.Fatalf("the remote quorum did not run in the proof that fetched: %+v", run.metrics)
	}
	if took < delay {
		t.Fatalf("the proof took %s, less than the holder's delay of %s: the slow holder was not on its path", took, delay)
	}
	if took >= window {
		t.Fatalf("the proof took %s, not inside one proof window of %s", took, window)
	}
	if err := verifyMaterialFile(filepath.Join(receiver.Root(), lacked.Digest[:2], lacked.Digest), lacked.Digest, lacked.Bytes); err != nil {
		t.Fatalf("the slowly served manifest was not kept: %v", err)
	}
}
