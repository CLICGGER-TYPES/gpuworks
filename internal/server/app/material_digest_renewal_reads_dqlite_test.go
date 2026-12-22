//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"path/filepath"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"gpuworks.ai/gpuworks/internal/server/materialdigest"
)

// contentReads counts read(2) calls on a set of files through inotify's
// IN_ACCESS. Opening a file or taking its metadata is not counted, so the
// cache's fingerprint checks are not reads; only reading content is.
type contentReads struct {
	fd    int
	paths map[int32]string
}

func watchContentReads(t *testing.T, paths []string) *contentReads {
	t.Helper()
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })
	w := &contentReads{fd: fd, paths: map[int32]string{}}
	for _, p := range paths {
		wd, err := syscall.InotifyAddWatch(fd, p, syscall.IN_ACCESS)
		if err != nil {
			t.Fatalf("watch %s: %v", p, err)
		}
		w.paths[int32(wd)] = p
	}
	return w
}

// drain returns the reads of each watched file since the last drain.
func (w *contentReads) drain(t *testing.T) map[string]int {
	t.Helper()
	got := map[string]int{}
	buf := make([]byte, 64<<10)
	for {
		n, err := syscall.Read(w.fd, buf)
		if errors.Is(err, syscall.EAGAIN) {
			return got
		}
		if err != nil {
			t.Fatal(err)
		}
		for off := 0; off+syscall.SizeofInotifyEvent <= n; {
			ev := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[off]))
			if ev.Mask&syscall.IN_ACCESS != 0 {
				got[w.paths[ev.Wd]]++
			}
			off += syscall.SizeofInotifyEvent + int(ev.Len)
		}
	}
}

// Renewals of unchanged material read no trust-root content in their
// material checks: three members with real database helpers, the seed's real
// candidate proof through CandidateMemberReady with its digest cache, and
// inotify on every trust-root file the admission lists (consumer paths and
// canonical copies). The first proof reads them. In the next three the only
// watched file read is master.key, which the proof's enrollment read takes
// whole each time with the rest of the enrollment bundle; the publications
// and the manifests' copies are read too, unwatched. The same proof without
// the cache reads master.key more often and reads the other files again, so
// the watch does see the material checks' reads (ADR 0109 decision 10,
// amendment of 2026-12-12).
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags dqlite,nosqlite3 -count=1 \
//	  -run TestNativeRenewalsOfUnchangedMaterialReadNoTrustRootContent ./internal/server/app
func TestNativeRenewalsOfUnchangedMaterialReadNoTrustRootContent(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	for i, bundle := range f.bundles {
		if err := replicateRequiredMaterials(ctx, bundle.dataDir, f.stores[i], bundle, "", true, enrollmentNativeLog()); err != nil {
			t.Fatal(err)
		}
	}
	bundle := f.bundles[0]
	root, err := filepath.EvalSymlinks(bundle.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	// Offset the cache clock past materialdigest's 2s racy-clean window so
	// trust-root files written moments ago by replicateRequiredMaterials are
	// treated as settled on fast CI hosts, matching cache_linux_test.go.
	cache, err := materialdigest.New(root, materialdigest.Options{
		Window:   15 * time.Second,
		Renewal:  5 * time.Second,
		MaxBytes: maxMaterialReplicaBytes,
		Now:      func() time.Time { return time.Now().Add(time.Minute) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cache.Close)
	seed := &App{cfg: Config{DataDir: bundle.dataDir}, store: f.stores[0], memberState: memberState{joinedClosed: true}, log: enrollmentNativeLog()}
	seed.materials.Digests.Store(cache)
	if ready, err := seed.CandidateMemberReady(ctx); !ready || err != nil {
		t.Fatalf("the first proof: ready=%t err=%v", ready, err)
	}
	first := cache.Stats()
	if first.Admitted == 0 || first.Reads == 0 {
		t.Fatalf("the first proof admitted or read nothing: %+v", first)
	}

	pointers, err := f.stores[0].AdmittedMaterialManifests(ctx, bundle.info.ClusterID)
	if err != nil {
		t.Fatal(err)
	}
	keys := materialDigestKeys(root, bundle.info.ClusterID, pointers)
	if len(keys) != first.Admitted {
		t.Fatalf("the admission lists %d keys, the cache %d", len(keys), first.Admitted)
	}
	paths := make([]string, 0, len(keys))
	for key := range keys {
		paths = append(paths, filepath.Join(root, key))
	}
	watch := watchContentReads(t, paths)
	master := filepath.Join(root, "master.key")
	if _, ok := keys["master.key"]; !ok {
		t.Fatal("master.key is not admitted")
	}

	enrollmentReads := -1
	for i := range 3 {
		recorder := &candidateProofRecorder{}
		proofCtx := context.WithValue(ctx, candidateProofMetricsKey{}, recorder)
		if ready, err := seed.CandidateMemberReady(proofCtx); !ready || err != nil {
			t.Fatalf("renewal %d: ready=%t err=%v", i, ready, err)
		}
		reads := watch.drain(t)
		if enrollmentReads < 0 {
			enrollmentReads = reads[master]
		}
		if len(reads) > 1 || reads[master] != enrollmentReads || enrollmentReads == 0 {
			t.Fatalf("renewal %d of unchanged material read trust-root content beyond the enrollment's master.key: %v", i, reads)
		}
		if m := recorder.Snapshot(); m.DigestAdmission.Calls != 1 {
			t.Fatalf("renewal %d: digest admission stage %+v, want one", i, m.DigestAdmission)
		}
	}
	if s := cache.Stats(); s.Reads != first.Reads || s.ReadBytes != first.ReadBytes {
		t.Fatalf("the cache read during renewals: %+v, after the first %+v", s, first)
	}

	seed.materials.Digests.Store(nil)
	if ready, err := seed.CandidateMemberReady(ctx); !ready || err != nil {
		t.Fatalf("the proof without the cache: ready=%t err=%v", ready, err)
	}
	reads := watch.drain(t)
	t.Logf("%d trust-root files watched; master.key read %d times per renewal by the enrollment read; without the cache %d files read, master.key %d times", len(paths), enrollmentReads, len(reads), reads[master])
	if len(reads) < 2 || reads[master] <= enrollmentReads {
		t.Fatalf("the proof without the cache read %v, want master.key more than the enrollment's %d reads and other files: the watch does not see the material checks", reads, enrollmentReads)
	}
}
