//go:build linux && dqlite

package app

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-1107. Three real members whose holder routes are open and have run
// their cleanup. A source's real pass publishes a new manifest, and no
// member runs a cleanup after it: the source and its peer serve the new
// manifest to a third member from the next request, and that member's
// readiness proof is ready; the superseded manifest, which a joiner's
// baseline may have pinned, is still served by both. A revoked source's manifest is refused from the
// next request after the revocation, with no cleanup either. The published
// manifests a holder serves are the ones its request reads, never the set a
// cleanup read before the publication (ADR 0148 decision 1).
//
//	go test -tags dqlite,linux -count=1 -run TestNativeANewPublicationIsServedBeforeAnyCleanup ./internal/server/app
func TestNativeANewPublicationIsServedBeforeAnyCleanup(t *testing.T) {
	b := newBatchFileFixture(t)
	ctx := b.ctx
	// Each member's cleanup after the setup passes has run.
	b.readPublications(t)
	if run := b.proveFirst(ctx); !run.ready || run.err != nil {
		t.Fatalf("proof before the new publication: ready=%t err=%v cause=%v", run.ready, run.err, run.cause)
	}
	// read asks holder for pointer's manifest on behalf of reader, on the
	// batch route the proof reads and on the single-copy route, which
	// carries the refusal's code.
	read := func(reader, holder int, pointer store.MaterialManifestRecord) error {
		t.Helper()
		origin := b.bundles[holder].info.PublicURL
		client, err := memberMaterialClient(b.bundles[reader], origin, b.keys[holder])
		if err != nil {
			t.Fatal(err)
		}
		defer client.CloseIdleConnections()
		if _, err := readRemoteMaterialReplica(ctx, client, origin, pointer.Digest, b.member(holder), maxMaterialManifestBytes); err != nil {
			return err
		}
		return verifyRemoteMaterialBatch(ctx, client, origin, []materialBatchItem{{Digest: pointer.Digest, Bytes: pointer.Bytes}}, b.member(holder))
	}

	// Member 1 holds a new agent override; its pass pushes the new manifest
	// to the others and commits the pointer.
	old, err := b.stores[0].MaterialManifestBySource(ctx, int64(b.member(1)))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.bundles[1].dataDir, "dl", "gwks-1107-new"), []byte("a new agent override"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := b.pass(1); err != nil {
		t.Fatalf("member 1 publishes: %v", err)
	}
	published, err := b.stores[0].MaterialManifestBySource(ctx, int64(b.member(1)))
	if err != nil || published.Digest == old.Digest {
		t.Fatalf("member 1's pass published no new manifest: %v (digest %s, was %s)", err, published.Digest, old.Digest)
	}
	for _, holder := range []int{1, 2} {
		if err := read(0, holder, published); err != nil {
			t.Fatalf("member 0 reads member 1's new manifest at member %d before any cleanup: %v", holder, err)
		}
	}
	// A joiner whose baseline pinned the superseded manifest still reads
	// it at both, until their next cleanup.
	for _, holder := range []int{1, 2} {
		if err := read(0, holder, old); err != nil {
			t.Fatalf("member 0 reads member 1's superseded manifest at member %d before any cleanup: %v", holder, err)
		}
	}
	if run := b.proveFirst(ctx); !run.ready || run.err != nil {
		t.Fatalf("proof after member 1's new publication, before any cleanup: ready=%t err=%v stage=%s cause=%v", run.ready, run.err, run.metrics.FailureStage, run.cause)
	}

	// Member 2's manifest, served while it is admitted, is refused once it
	// is revoked, with no cleanup in between.
	b.readPublications(t)
	third, err := b.stores[0].MaterialManifestBySource(ctx, int64(b.member(2)))
	if err != nil {
		t.Fatal(err)
	}
	if err := read(0, 1, third); err != nil {
		t.Fatalf("member 0 reads member 2's manifest at member 1: %v", err)
	}
	b.revokeThird(t, ctx)
	err = read(0, 1, third)
	if code := materialManifestRefusalCode(err); code != messages.ErrorMaterialReadForbidden {
		t.Fatalf("member 0 reads the revoked member 2's manifest at member 1: %v (code %q), want 403 %s", err, code, messages.ErrorMaterialReadForbidden)
	}
	if errors.Is(err, errMaterialNotHeld) {
		t.Fatalf("a refusal read as not held: %v", err)
	}
}
