//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-609 on three native members: one member writes a model logo and
// commits its reference, which every member sees at once. The logo is data
// (ADR 0148 decisions 1 and 2): no member publishes a manifest for it, no
// member closes while the others lack it, and every member's full sync
// brings it, also back to a member that lost it.
func TestNativeARegisteredModelLogoReachesEveryMemberWithoutAPublication(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	pass := func(i int, installed string) error {
		return replicateRequiredMaterials(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], installed, installed == "", enrollmentNativeLog())
	}
	pointer := func(i int) store.MaterialManifestRecord {
		t.Helper()
		record, err := f.stores[i].MaterialManifestBySource(ctx, int64(f.databases[i].ID))
		if err != nil {
			t.Fatal(err)
		}
		return record
	}
	selfCheck := func(i int) error {
		t.Helper()
		sourceID, sourceKey, expected, members, err := materialSenderMembers(ctx, f.stores[i], f.bundles[i])
		if err != nil {
			t.Fatal(err)
		}
		_, err = checkMaterialReplicationRestart(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], sourceID, sourceKey, expected, members, nil)
		return err
	}
	ready := func(i int) {
		t.Helper()
		ok, err := checkJoinedStoreMaterialReadiness(ctx, f.stores[i], f.bundles[i], f.databases[i].ID, Config{DataDir: f.bundles[i].dataDir})
		if err != nil || !ok {
			t.Fatalf("member %d lost its readiness proof: ready=%v err=%v", i, ok, err)
		}
	}
	for i := range f.bundles {
		if err := pass(i, ""); err != nil {
			t.Fatalf("initial publication of member %d: %v", i, err)
		}
	}
	published := []store.MaterialManifestRecord{pointer(0), pointer(1), pointer(2)}

	// The registering member writes the logo, then commits the reference.
	body := []byte("ModelScope avatar of Qwen/Qwen2.5-3B-Instruct")
	name := materialTestDigest(body) + ".jpg"
	for i, bundle := range f.bundles {
		if err := os.MkdirAll(filepath.Join(bundle.dataDir, "model-logos"), 0755); err != nil {
			t.Fatalf("member %d logo directory: %v", i, err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.bundles[0].dataDir, "model-logos", name), body, 0644); err != nil {
		t.Fatal(err)
	}
	if err := f.stores[0].DB().WithContext(ctx).Create(&store.Model{Source: "modelscope", SourceID: "Qwen/Qwen2.5-3B-Instruct", Revision: "main", Name: "Qwen2.5-3B-Instruct", LogoPath: name}).Error; err != nil {
		t.Fatal(err)
	}

	// No manifest lists the logo and no check waits for one: every proof
	// and self-check holds, and no pass publishes it.
	for i := range f.bundles {
		if err := selfCheck(i); err != nil {
			t.Fatalf("member %d self-check on a new logo closes=%v: %v", i, materialReplicationFailureInvalidates(err), err)
		}
		if err := pass(i, published[i].Digest); err != nil {
			t.Fatalf("member %d pass on a new logo closes=%v: %v", i, materialReplicationFailureInvalidates(err), err)
		}
		if got := pointer(i); got.Digest != published[i].Digest {
			t.Fatalf("member %d published a manifest for a model logo", i)
		}
		ready(i)
	}

	// Full syncs: the registering member keeps a canonical copy and the
	// others fetch it.
	var members materialSyncMembers
	consumer := func(i int) string { return filepath.Join(f.bundles[i].dataDir, "model-logos", name) }
	everyMember := func() bool {
		for i := range f.bundles {
			if got, err := os.ReadFile(consumer(i)); err != nil || string(got) != string(body) {
				return false
			}
		}
		return true
	}
	if f.syncUntil(t, ctx, &members, 3, everyMember) == 0 {
		t.Fatal("not every member has the logo after three full syncs")
	}
	for i := range f.bundles {
		ready(i)
		if err := selfCheck(i); err != nil {
			t.Fatalf("member %d self-check after every member has the logo: %v", i, err)
		}
	}

	// The registering member then loses the logo and its copy while the
	// reference stays. That is no verdict on it (ADR 0148 decision 1): its
	// checks hold, and its next full sync fetches the logo again.
	digest := materialTestDigest(body)
	for _, lost := range []string{consumer(0), filepath.Join(f.bundles[0].dataDir, "material-replicas", digest[:2], digest)} {
		if err := os.Remove(lost); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	ready(0)
	if err := selfCheck(0); err != nil {
		t.Fatalf("source self-check after losing its logo: %v", err)
	}
	if err := pass(0, ""); err != nil && materialReplicationFailureInvalidates(err) {
		t.Fatalf("source pass after losing its logo would close it: %v", err)
	}
	if f.syncUntil(t, ctx, &members, 3, everyMember) == 0 {
		t.Fatal("the source did not get its lost logo back within three full syncs")
	}
}
