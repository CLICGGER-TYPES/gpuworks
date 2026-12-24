//go:build linux && dqlite

package app

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// The leader installs a marketplace release and loses the lead. The new
// leader reads the signed original from it at once, the third member gets it
// with its next completion, and both still have it after more cleanups and
// with the old leader stopped.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_DQLITE_CLIENT=upstream go test -tags dqlite,linux -count=1 -run TestNativeACatalogOriginalOutlivesTheLeaderThatInstalledIt ./internal/server/app
func TestNativeACatalogOriginalOutlivesTheLeaderThatInstalledIt(t *testing.T) {
	b := newBatchFileFixture(t)
	ctx := b.ctx
	var members materialSyncMembers
	files := make([]*packages.Store, len(b.bundles))
	for i, bundle := range b.bundles {
		member := b.memberApp(&members, i)
		member.enrollment = &enrollmentServer{materialReceiver: b.receivers[i]}
		s, err := packages.New(filepath.Join(bundle.dataDir, "catalog-packages"))
		if err != nil {
			t.Fatal(err)
		}
		s.SetMaterials(memberdata.NewMaterials(clusterMaterialHolder{S: member.matSvc(), Bundle: bundle.materialBundle()}))
		files[i] = s
	}
	old := b.leaderIndex(t, ctx)
	raw := []byte("# signed original\nmodels: []\n")
	digest := tokenizerDigestOf(raw)
	sha := "sha256:" + digest
	if _, err := files[old].PutReceived(sha, raw); err != nil {
		t.Fatal(err)
	}
	if err := files[old].KeepReceived(ctx, sha, int64(len(raw))); err != nil {
		t.Fatal(err)
	}
	installMarketRelease(t, b.stores[old], "P1", sha)

	next := (old + 1) % len(files)
	leaderChangeTransfer(t, ctx, b.databases, 1, b.member(old), b.member(next))
	if got, err := files[next].ReadReceived(sha, 1<<20); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("the new leader reads the original: %q, %v", got, err)
	}

	path := func(i int) string {
		return filepath.Join(b.bundles[i].dataDir, "catalog-packages", "received", digest)
	}
	third := (old + 2) % len(files)
	if b.syncUntil(t, ctx, &members, 5, func() bool { got, err := os.ReadFile(path(third)); return err == nil && bytes.Equal(got, raw) }) == 0 {
		t.Fatal("the third member never completed the original")
	}
	b.syncUntil(t, ctx, &members, 3, func() bool { return false })
	b.set(&b.down, old, true)
	for _, i := range []int{next, third} {
		if got, err := files[i].ReadReceived(sha, 1<<20); err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("member %d with the installer stopped: %q, %v", i, got, err)
		}
		if _, err := os.Stat(path(i)); err != nil {
			t.Fatal(err)
		}
	}
}
