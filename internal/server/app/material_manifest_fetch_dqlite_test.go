//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// GWKS-941: a member whose proof finds no copy of a source's published
// manifest or of a non-secret file it lists, because the source published
// while it could not take the push, fetches it by digest from the members
// that hold it, installs what it fetched, and is ready in that same proof, instead of after the source's next full
// push. A fetch that fails leaves the proof not ready, which is no verdict:
// a joining member keeps waiting (ADR 0148 decision 8).
//
//	go test -tags dqlite,linux -count=1 -run TestNativeAProofFetchesTheManifestItLacks ./internal/server/app
func TestNativeAProofFetchesTheManifestItLacks(t *testing.T) {
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	prove := func() (bool, CandidateProofMetrics, error, error) {
		recorder := &candidateProofRecorder{}
		proofCtx := context.WithValue(ctx, candidateProofMetricsKey{}, recorder)
		ready, err := checkJoinedStoreMaterialReadiness(proofCtx, f.stores[0], f.bundles[0], f.databases[0].ID, Config{DataDir: filepath.Dir(f.receivers[0].Root())})
		_, cause := recorder.Failure()
		return ready, recorder.Snapshot(), cause, err
	}
	if ready, metrics, _, err := prove(); !ready || err != nil {
		t.Fatalf("baseline proof: ready=%t metrics=%+v err=%v", ready, metrics, err)
	}
	receiver := f.receivers[0]
	copyOf := func(index int, digest string) string {
		return filepath.Join(f.receivers[index].Root(), digest[:2], digest)
	}
	forget := func(digest string) {
		t.Helper()
		if err := f.stores[0].ForgetLocalMaterialCopies(ctx, receiver.MemberID(), []string{digest}); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(index int, digest string) {
		t.Helper()
		if err := os.Remove(copyOf(index, digest)); err != nil {
			t.Fatal(err)
		}
	}
	holds := func(name, digest string, size int64) {
		t.Helper()
		if err := verifyMaterialFile(copyOf(0, digest), digest, size); err != nil {
			t.Fatalf("%s: member 0 does not hold the manifest: %v", name, err)
		}
		if err := checkReceivedMaterialRow(ctx, f.stores[0], receiver, digest, copyOf(0, digest)); err != nil {
			t.Fatalf("%s: member 0 has no index row of the manifest: %v", name, err)
		}
	}
	ready := func(name string) {
		t.Helper()
		if ready, metrics, cause, err := prove(); !ready || err != nil {
			t.Fatalf("%s: the proof did not fetch the manifest and become ready: metrics=%+v cause=%v err=%v", name, metrics, cause, err)
		}
	}
	notReady := func(name string) error {
		t.Helper()
		ready, metrics, cause, err := prove()
		if ready || err != nil || metrics.FailureStage != string(proofStageReceivedManifest) {
			t.Fatalf("%s: ready=%t err=%v metrics=%+v, want not ready at received_manifest", name, ready, err, metrics)
		}
		if !joinMaterialsPending(proofStageReceivedManifest, cause, err) {
			t.Fatalf("%s: a manifest no member could give was taken as an answer: %v", name, cause)
		}
		return cause
	}

	// Never received: no index row and no bytes.
	never := f.pointers[1]
	forget(never.Digest)
	remove(0, never.Digest)
	ready("never received")
	holds("never received", never.Digest, never.Bytes)

	// A push that wrote the bytes but not the index row: the row is written.
	forget(never.Digest)
	ready("no index row")
	holds("no index row", never.Digest, never.Bytes)

	// A lost copy: the row stays, the bytes are gone.
	lost := f.pointers[0]
	remove(0, lost.Digest)
	ready("lost copy")
	holds("lost copy", lost.Digest, lost.Bytes)

	// A non-secret file the manifest lists, never received and not
	// installed: fetched, indexed and installed in the same proof.
	override := []byte("tiny agent override")
	overrideDigest := materialTestDigest(override)
	installed := filepath.Join(filepath.Dir(receiver.Root()), "dl", "tiny-agent")
	forget(overrideDigest)
	remove(0, overrideDigest)
	if err := os.Remove(installed); err != nil {
		t.Fatal(err)
	}
	ready("listed file")
	holds("listed file", overrideDigest, int64(len(override)))
	if got, err := os.ReadFile(installed); err != nil || !bytes.Equal(got, override) {
		t.Fatalf("listed file: the fetched agent override was not installed: %q %v", got, err)
	}

	// Members that answer with other bytes give no copy.
	forget(never.Digest)
	remove(0, never.Digest)
	f.mu.Lock()
	f.intercept = func(index int, w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || r.URL.Path != materialReplicaPath+"/"+never.Digest {
			return false
		}
		w.Header().Set("X-Gpuworks-Material-Member", fmt.Sprint(f.databases[index].ID))
		w.Header().Set("Content-Length", fmt.Sprint(never.Bytes))
		_, _ = w.Write(bytes.Repeat([]byte{'y'}, int(never.Bytes)))
		return true
	}
	f.mu.Unlock()
	notReady("other bytes")
	if _, err := os.Lstat(copyOf(0, never.Digest)); !os.IsNotExist(err) {
		t.Fatalf("other bytes were kept as the manifest: %v", err)
	}
	f.mu.Lock()
	f.intercept = nil
	f.mu.Unlock()

	// No member holds it any longer.
	remove(1, never.Digest)
	remove(2, never.Digest)
	if cause := notReady("not held"); !bytes.Contains([]byte(cause.Error()), []byte(errMaterialNotHeld.Error())) {
		t.Fatalf("the proof's cause does not say why the fetch failed: %v", cause)
	}
	if _, err := os.Lstat(copyOf(0, never.Digest)); !os.IsNotExist(err) {
		t.Fatalf("a fetch that failed left a file: %v", err)
	}
}
