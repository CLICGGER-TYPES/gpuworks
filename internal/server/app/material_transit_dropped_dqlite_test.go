//go:build linux && dqlite

package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A member that drops its transit copy of a manifest a source pushed to it,
// by its cleanup or a restart, before the source publishes, answers "not
// received" when the source asks it to confirm, although the source holds
// its receipt. That refusal of the source's own just-pushed manifest is
// pending, not a verdict: the source's pass does not close it, and its next
// pass pushes the manifest again (ADR 0148 decisions 1 and 4).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestNativeAMemberThatDroppedAPushedTransitDoesNotCloseItsSource ./internal/server/app
func TestNativeAMemberThatDroppedAPushedTransitDoesNotCloseItsSource(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Second)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	pass := func(i int) error {
		return replicateRequiredMaterials(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], "", true, enrollmentNativeLog())
	}
	for i := range f.bundles {
		// Setup only: on a loaded machine a peer may answer that the
		// manifest changed while it checked; the next pass completes it.
		var err error
		for range 3 {
			if err = pass(i); err == nil {
				break
			}
		}
		if err != nil {
			t.Fatalf("initial publication of member %d: %v", i, err)
		}
	}
	pointer := func() string {
		t.Helper()
		record, err := f.stores[0].MaterialManifestBySource(ctx, int64(f.databases[0].ID))
		if err != nil {
			t.Fatal(err)
		}
		return record.Digest
	}
	before := pointer()

	// A new agent override, for another architecture: the source's next
	// pass pushes a new manifest that lists it.
	override := filepath.Join(f.bundles[0].dataDir, "dl", "tiny-agent-arm64")
	if err := os.WriteFile(override, []byte("a new agent override for arm64 nodes"), 0600); err != nil {
		t.Fatal(err)
	}

	// When the source asks member 1 to confirm the new manifest, member 1
	// has dropped it: its copy and the copy's index row are gone, as its
	// cleanup leaves them once the transit ended before the publication.
	var dropped atomic.Bool
	f.mu.Lock()
	f.intercept = func(index int, _ http.ResponseWriter, r *http.Request) bool {
		if index != 1 || r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, materialManifestPath+"/") || dropped.Load() {
			return false
		}
		digest := path.Base(path.Dir(r.URL.Path))
		if digest == before || !validMaterialDigest(digest) {
			return false
		}
		if err := f.stores[1].ForgetLocalMaterialCopies(r.Context(), f.databases[1].ID, []string{digest}); err != nil {
			t.Errorf("forgetting member 1's index row of the pushed manifest: %v", err)
		}
		if err := os.Remove(filepath.Join(f.receivers[1].root, digest[:2], digest)); err != nil {
			t.Errorf("removing member 1's copy of the pushed manifest: %v", err)
		}
		dropped.Store(true)
		return false
	}
	f.mu.Unlock()
	t.Cleanup(func() {
		f.mu.Lock()
		f.intercept = nil
		f.mu.Unlock()
	})

	err := pass(0)
	if !dropped.Load() {
		t.Fatalf("the pass never asked member 1 to confirm the new manifest: %v", err)
	}
	var pending *materialMemberPending
	if materialReplicationFailureInvalidates(err) || !errors.As(err, &pending) {
		t.Fatalf("the source's pass after member 1 dropped the pushed manifest: %v (outcome %q), want pending on member 1", err, materialPassOutcomeOf(err))
	}

	// The next pass pushes it again, and member 1 confirms it.
	if err := pass(0); err != nil {
		t.Fatalf("the next pass after member 1 dropped the pushed manifest: %v (outcome %q)", err, materialPassOutcomeOf(err))
	}
	if pointer() == before {
		t.Fatal("the new manifest was never published")
	}
	if _, err := os.Lstat(filepath.Join(f.receivers[1].root, pointer()[:2], pointer())); err != nil {
		t.Fatalf("member 1 holds no copy of the new manifest after the next pass: %v", err)
	}
}

// The two ticks of the real replication loop, at App level, when a peer no
// longer holds the published manifest it acknowledged: the state a peer is
// left in when its first cleanup after a restart read the pointers before
// the publication committed, and its transit was gone (ADR 0148 decisions 1
// and 4). Calling the real cleanup after the commit cannot produce it: that
// cleanup keeps every manifest a pointer names. So the test removes the
// peer's copy and its index row the way that cleanup does, through the same
// store method, and runs member 0's loop.
//
// The startup tick (no installed digest yet) and a later self-check each
// hear "not received" from a member with a receipt. Both take it as
// pending, push the manifest again and install it; the member never closes.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run 'TestNativeAPeerThatLostAnAcknowledgedManifest' ./internal/server/app
func TestNativeAPeerThatLostAnAcknowledgedManifestIsPendingAtBothTicks(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Second)
	defer cancel()
	f := publishedTransitFixture(t, ctx)
	digest, bytes := f.pointerOf(t, ctx, 0)
	if ok, err := f.stores[0].HasMaterialRemoteReceipt(ctx, digest, f.databases[1].ID, bytes); err != nil || !ok {
		t.Fatalf("member 0 holds no receipt of member 1 for its manifest: %v %v", ok, err)
	}
	copyOf := filepath.Join(f.receivers[1].root, digest[:2], digest)
	drop := func() {
		t.Helper()
		if err := f.stores[1].ForgetLocalMaterialCopies(ctx, f.databases[1].ID, []string{digest}); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(copyOf); err != nil {
			t.Fatal(err)
		}
	}
	held := func() bool {
		_, err := os.Lstat(copyOf)
		return err == nil
	}
	quiet := func(stage string, causes []admissionCloseCause) {
		t.Helper()
		if slices.ContainsFunc(causes, func(c admissionCloseCause) bool { return c != closeProofExpired }) {
			t.Fatalf("%s: member 0 closed with %v", stage, causes)
		}
	}

	// The startup tick.
	drop()
	m := startVetoMember(t, ctx, f)
	m.run(ctx)
	m.passesEnd(t, ctx, 1)
	quiet("the startup tick", m.causesSince(0))
	if !held() {
		t.Fatal("the startup tick's full pass did not push the manifest to member 1 again")
	}

	// A later self-check: the loop has an installed digest now.
	m.settle(t, ctx)
	before := len(m.causesSince(0))
	drop()
	for !held() {
		select {
		case <-ctx.Done():
			t.Fatalf("no self-check pushed the manifest to member 1 again (closes %v)", m.causesSince(before))
		case <-time.After(50 * time.Millisecond):
		}
	}
	m.passesEnd(t, ctx, 1)
	quiet("the self-check tick", m.causesSince(before))
	if p, _ := f.pointerOf(t, ctx, 0); p != digest {
		t.Fatalf("the publication changed from %s to %s", digest, p)
	}
}

// A member that restarts in the middle of a source's pass forgets every
// transit, and its first cleanup drops the manifest the source has just
// pushed to it. The source's upload of an entry that manifest lists then
// meets MATERIAL_TRANSFER_FORBIDDEN. After this pass's manifest push that
// refusal is pending, not a verdict: the pass publishes with the other
// member and does not close the source, and its next pass pushes the
// manifest and the entry again (ADR 0148 decisions 1 and 4).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestNativeAMemberThatRestartsMidPassRefusesAnEntryUploadAsPending ./internal/server/app
func TestNativeAMemberThatRestartsMidPassRefusesAnEntryUploadAsPending(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Second)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	pass := func(i int) error {
		return replicateRequiredMaterials(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], "", true, enrollmentNativeLog())
	}
	publishSetupManifests(t, len(f.bundles), pass)
	before, _ := f.pointerOf(t, ctx, 0)

	// A new agent override: the source's next pass pushes a new manifest
	// that lists it, then uploads it.
	content := []byte("a new agent override for arm64 nodes")
	if err := os.WriteFile(filepath.Join(f.bundles[0].dataDir, "dl", "tiny-agent-arm64"), content, 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	entry := hex.EncodeToString(sum[:])

	// Member 1 restarts just before the upload reaches it: its transits are
	// gone, and so are its copy of the new manifest and the copy's index row,
	// as its first cleanup leaves them.
	var restarted atomic.Bool
	f.mu.Lock()
	f.intercept = func(index int, _ http.ResponseWriter, r *http.Request) bool {
		if index != 1 || r.Method != http.MethodPost || r.URL.Path != materialReplicaPath+"/"+entry || restarted.Load() {
			return false
		}
		holders := f.receivers[1].holders
		holders.mu.Lock()
		var manifests []string
		for _, transit := range holders.transit {
			manifests = append(manifests, transit.manifest)
		}
		holders.transit = nil
		holders.mu.Unlock()
		for _, digest := range manifests {
			if digest == before {
				continue
			}
			if err := f.stores[1].ForgetLocalMaterialCopies(r.Context(), f.databases[1].ID, []string{digest}); err != nil {
				t.Errorf("forgetting member 1's index row of the pushed manifest: %v", err)
			}
			if err := os.Remove(filepath.Join(f.receivers[1].root, digest[:2], digest)); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("removing member 1's copy of the pushed manifest: %v", err)
			}
		}
		// A restarted member also starts with no cached manifest parses from
		// before the restart; clearing them after removing the dropped copy
		// prevents admitsPublishedEntry from serving a stale pre-restart
		// parse when member 2 happened to publish the new manifest first.
		holders.mu.Lock()
		holders.manifests = nil
		holders.misses = nil
		holders.recent = nil
		holders.mu.Unlock()
		restarted.Store(true)
		return false
	}
	f.mu.Unlock()
	t.Cleanup(func() {
		f.mu.Lock()
		f.intercept = nil
		f.mu.Unlock()
	})

	// Member 2 verifies the new manifest, so the pass publishes it; member
	// 1 is left for the next pass, and the pass ends without an error.
	err := pass(0)
	if !restarted.Load() {
		t.Fatalf("the pass never uploaded the new agent override to member 1: %v", err)
	}
	if err != nil {
		t.Fatalf("the source's pass after member 1 restarted before the upload: %v (outcome %q, closes %v), want member 1 pending", err, materialPassOutcomeOf(err), materialReplicationFailureInvalidates(err))
	}
	if _, err := os.Lstat(filepath.Join(f.receivers[1].root, entry[:2], entry)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("member 1 after it refused the upload: %v, want no copy of the new agent override", err)
	}

	// The next pass pushes the manifest and the entry again.
	if err := pass(0); err != nil {
		t.Fatalf("the next pass after member 1 restarted: %v (outcome %q)", err, materialPassOutcomeOf(err))
	}
	after, _ := f.pointerOf(t, ctx, 0)
	if after == before {
		t.Fatal("the new manifest was never published")
	}
	for _, digest := range []string{after, entry} {
		if _, err := os.Lstat(filepath.Join(f.receivers[1].root, digest[:2], digest)); err != nil {
			t.Fatalf("member 1 holds no copy of %s after the next pass: %v", digest, err)
		}
	}
}

// A peer that holds the manifest and still answers "not received" to every
// confirmation is not skipped forever: the self-check takes it as pending,
// the installation that follows pushed it nothing, and its refusal there is
// the verdict that closes member 0 (pushedMaterialRefusal).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run 'TestNativeAPeerThatKeepsRefusingAManifestItHoldsClosesItsSource' ./internal/server/app
func TestNativeAPeerThatKeepsRefusingAManifestItHoldsClosesItsSource(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Second)
	defer cancel()
	f := publishedTransitFixture(t, ctx)
	digest, _ := f.pointerOf(t, ctx, 0)
	m := startVetoMember(t, ctx, f)
	var refused atomic.Int32
	m.intercept(f, func(index int, w http.ResponseWriter, r *http.Request) bool {
		if index != 1 || r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, materialManifestPath+"/"+digest+"/") {
			return false
		}
		refused.Add(1)
		refuseMaterialManifest(w, manifestNotCurrent, fmt.Errorf("%w: member 1 answers so to every confirmation", errMaterialNeverReceived))
		return true
	})
	m.run(ctx)
	for !slices.ContainsFunc(m.causesSince(0), func(c admissionCloseCause) bool { return c != closeProofExpired }) {
		select {
		case <-ctx.Done():
			t.Fatalf("member 0 never closed beside a member that refuses every confirmation (%d refusals, failures %v)", refused.Load(), m.passFailures())
		case <-time.After(50 * time.Millisecond):
		}
	}
	if !slices.ContainsFunc(m.passFailures(), func(err error) bool {
		var pending *materialMemberPending
		return materialManifestRefusalCode(err) == "MATERIAL_MANIFEST_NOT_RECEIVED" && !errors.As(err, &pending) && materialReplicationFailureInvalidates(err)
	}) {
		t.Fatalf("no pass failure carries member 1's refusal as a verdict: %v", m.passFailures())
	}
}

// publishedTransitFixture is three native members, each with its manifest
// published and installed on the others.
func publishedTransitFixture(t *testing.T, ctx context.Context) *candidateGrantFixture {
	t.Helper()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	publishSetupManifests(t, len(f.bundles), func(i int) error {
		return replicateRequiredMaterials(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], "", true, enrollmentNativeLog())
	})
	return f
}

// pointerOf answers member i's published manifest digest and length.
func (f *candidateGrantFixture) pointerOf(t *testing.T, ctx context.Context, i int) (string, int64) {
	t.Helper()
	record, err := f.stores[i].MaterialManifestBySource(ctx, int64(f.databases[i].ID))
	if err != nil {
		t.Fatal(err)
	}
	return record.Digest, record.Bytes
}
