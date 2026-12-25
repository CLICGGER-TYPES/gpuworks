//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/materialdigest"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// holderDigestCache gives the fixture's receiver a digest cache over its
// data directory, as the member's material service has, admitted from the
// fixture's publications.
func holderDigestCache(t *testing.T, f *candidateRemoteSetFixture, now func() time.Time) *materialdigest.Cache {
	t.Helper()
	root, err := filepath.EvalSymlinks(filepath.Dir(f.root))
	if err != nil {
		t.Fatal(err)
	}
	cache, err := materialdigest.New(root, materialdigest.Options{Window: 15 * time.Second, Renewal: 5 * time.Second, Now: now, MaxBytes: maxMaterialReplicaBytes})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cache.Close)
	if err := admitMaterialDigests(t.Context(), f.store, nil, cache, f.clusterID); err != nil {
		t.Fatal(err)
	}
	f.receiver.SetDigests(cache)
	return cache
}

func headStatus(t *testing.T, f *candidateRemoteSetFixture, item materialBatchItem) (int, http.Header) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodHead, f.server.URL+materialReplicaPath+"/"+item.Digest, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := f.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	return response.StatusCode, response.Header
}

// The holder answers a HEAD probe of an admitted trust-root copy from its
// digest cache: the second probe within 2W reads nothing; a deleted or
// rewritten copy answers 404 on the next probe; a restarted material service
// (a new cache) reads once; a holder whose routes are closed answers exactly
// as without a cache; a stopped cache answers 503 verification-interrupted
// at once, which the prover takes as no verdict (ADR 0109 decision 10,
// amendment of 2026-12-12).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestHolderProbeAnswersFromTheDigestCache$'
func TestHolderProbeAnswersFromTheDigestCache(t *testing.T) {
	f := newCandidateRemoteSetFixture(t, 7)
	clock := &materialTestClock{now: time.Now().Add(time.Minute)}
	body := bytes.Repeat([]byte("L"), int(maxMaterialBatchBytes)+1)
	large := f.put(body)
	f.source(11, []materialBatchItem{large})
	cache := holderDigestCache(t, f, clock.Now)
	if !cache.Admitted(filepath.Join(materialCopiesDirectory, large.Digest[:2], large.Digest)) {
		t.Fatal("the published copy was not admitted")
	}
	if err := probeRemoteMaterialReplica(t.Context(), f.client, f.server.URL, large.Digest, large.Bytes, 7); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Second)
	if err := probeRemoteMaterialReplica(t.Context(), f.client, f.server.URL, large.Digest, large.Bytes, 7); err != nil {
		t.Fatal(err)
	}
	if s := cache.Stats(); s.Reads != 1 || s.Hits != 1 {
		t.Fatalf("two probes within 2W: %+v, want one read and one hit", s)
	}

	// A restarted material service has a new cache: its first probe reads.
	restarted := holderDigestCache(t, f, clock.Now)
	cache.Close()
	if err := probeRemoteMaterialReplica(t.Context(), f.client, f.server.URL, large.Digest, large.Bytes, 7); err != nil {
		t.Fatal(err)
	}
	if s := restarted.Stats(); s.Reads != 1 {
		t.Fatalf("the restarted holder's first probe: %+v, want one read", s)
	}

	// Closed holder routes answer the same with and without a cache.
	f.receiver.Holders().SetClosure(func() materialHolderClosure {
		return materialHolderClosure{Code: messages.ErrorClusterDataSuperseded}
	})
	cachedCode, cachedHeader := headStatus(t, f, large)
	f.receiver.SetDigests(nil)
	plainCode, plainHeader := headStatus(t, f, large)
	f.receiver.SetDigests(restarted)
	if cachedCode != plainCode || cachedHeader.Get(materialManifestRefusalHeader) != plainHeader.Get(materialManifestRefusalHeader) || cachedHeader.Get(materialRefusalHeader) != plainHeader.Get(materialRefusalHeader) {
		t.Fatalf("closed holder: cached %d %v, without a cache %d %v", cachedCode, cachedHeader, plainCode, plainHeader)
	}
	if cachedCode == http.StatusOK {
		t.Fatal("a closed holder confirmed its copy")
	}
	f.receiver.Holders().SetClosure(func() materialHolderClosure { return materialHolderClosure{} })

	// A rewritten copy (same length, other bytes) and a deleted one answer
	// 404 on the next probe.
	path := filepath.Join(f.root, large.Digest[:2], large.Digest)
	corrupt := bytes.Clone(body)
	corrupt[0] ^= 1
	awaitLaterFileTick(t, path)
	if err := os.WriteFile(path, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Minute) // the rewrite is older than the next digest
	if code, _ := headStatus(t, f, large); code != http.StatusNotFound {
		t.Fatalf("rewritten copy: HEAD %d, want 404", code)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}

	// A stopped cache: 503 verification-interrupted at once, no read; the
	// prover counts it as no vote, not as missing bytes.
	restarted.Close()
	reads := restarted.Stats().Reads
	code, header := headStatus(t, f, large)
	if code != http.StatusServiceUnavailable || header.Get(materialRefusalHeader) != materialRefusalInterrupted {
		t.Fatalf("stopped cache: HEAD %d %v, want 503 %s", code, header, materialRefusalInterrupted)
	}
	err := probeRemoteMaterialReplica(t.Context(), f.client, f.server.URL, large.Digest, large.Bytes, 7)
	if err == nil || !peerUnreachable(err) {
		t.Fatalf("stopped cache: probe %v, want an unreachable peer", err)
	}
	if restarted.Stats().Reads != reads {
		t.Fatal("a stopped cache read the file")
	}

	f.receiver.SetDigests(nil)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if code, _ := headStatus(t, f, large); code != http.StatusNotFound {
		t.Fatalf("deleted copy: HEAD %d, want 404", code)
	}
}

// A copy outside the admission set, as the data-tier copies of ADR 0115's
// majority hold are, is hashed by the probe itself, as without a cache: the
// table, the reads and the refresher's queue do not change.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestDataTierProbeLeavesTheDigestCacheAsItWas$'
func TestDataTierProbeLeavesTheDigestCacheAsItWas(t *testing.T) {
	f := newCandidateRemoteSetFixture(t, 7)
	clock := &materialTestClock{now: time.Now().Add(time.Minute)}
	trust := f.put(bytes.Repeat([]byte("T"), 64))
	f.source(11, []materialBatchItem{trust})
	cache := holderDigestCache(t, f, clock.Now)
	if _, verdict := probeHeldMaterial(t.Context(), f.receiver, trust.Digest); verdict != materialProbeHeld {
		t.Fatalf("trust-root copy: %v", verdict)
	}
	before := cache.Stats()
	for i := range 20 {
		data := f.put(bytes.Repeat([]byte{byte('a' + i)}, 128))
		size, verdict := probeHeldMaterial(t.Context(), f.receiver, data.Digest)
		if verdict != materialProbeHeld || size != data.Bytes {
			t.Fatalf("data-tier copy %d: %d %v", i, size, verdict)
		}
	}
	after := cache.Stats()
	if after.Entries != before.Entries || after.Admitted != before.Admitted || after.Reads != before.Reads {
		t.Fatalf("data-tier probes changed the cache: before %+v, after %+v", before, after)
	}
	if h := cache.Health(); h.Entries != before.Admitted {
		t.Fatalf("the refresher counts %d keys, want the %d admitted", h.Entries, before.Admitted)
	}
}

// proofContext is a proof's context: a stage recorder and the cache.
func proofContext(t *testing.T, cache *materialdigest.Cache) (context.Context, *candidateProofRecorder) {
	recorder := &candidateProofRecorder{}
	return withMaterialDigests(context.WithValue(t.Context(), candidateProofMetricsKey{}, recorder), cache), recorder
}

// newProofDigestCache is a cache over a fresh data directory holding
// master.key, admitted.
func newProofDigestCache(t *testing.T, clock *materialTestClock) (*materialdigest.Cache, string, []byte, string) {
	t.Helper()
	dataDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dataDir, materialCopiesDirectory), 0o700); err != nil {
		t.Fatal(err)
	}
	cache, err := materialdigest.New(dataDir, materialdigest.Options{Window: 15 * time.Second, Renewal: 5 * time.Second, Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cache.Close)
	body := []byte("master secret bytes")
	if err := os.WriteFile(filepath.Join(dataDir, "master.key"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	cache.Admit(cache.BeginAdmission(), map[string]int64{"master.key": int64(len(body)), "via/master.key": int64(len(body))})
	return cache, dataDir, body, materialTestDigest(body)
}

// The proof's local checks go through the cache the context carries: an
// unchanged file is read once; a changed one is a finding; a missing one is
// still missing; one that changes while its digest is taken, a digest past
// 3W and a stopped cache leave the proof unanswered, not "not ready"; past
// 3W under its own stage.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestProofLocalChecksUseTheDigestCache$'
func TestProofLocalChecksUseTheDigestCache(t *testing.T) {
	clock := &materialTestClock{now: time.Now().Add(time.Minute)}
	cache, dataDir, body, digest := newProofDigestCache(t, clock)
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for i := range 3 {
		ctx, _ := proofContext(t, cache)
		if err := verifyRootMaterial(ctx, root, "master.key", digest, int64(len(body))); err != nil {
			t.Fatalf("renewal %d, consumer path: %v", i, err)
		}
		if err := verifyReceivedMaterial(ctx, filepath.Join(dataDir, "master.key"), digest, int64(len(body))); err != nil {
			t.Fatalf("renewal %d, received path: %v", i, err)
		}
		clock.Advance(time.Second)
	}
	if s := cache.Stats(); s.Reads != 1 || s.Hits != 5 {
		t.Fatalf("three renewals of an unchanged file: %+v, want one read", s)
	}

	// Past 3W with no refresher: no answer, under local_digest_stale, and
	// the file is not read inline.
	clock.Advance(45 * time.Second)
	ctx, recorder := proofContext(t, cache)
	err = verifyRootMaterial(ctx, root, "master.key", digest, int64(len(body)))
	if _, perr := materialReadinessFailure(t.Context(), err); !errors.Is(perr, context.DeadlineExceeded) {
		t.Fatalf("a stale digest: %v (%v), want no answer", err, perr)
	}
	stage, cause := recorder.Failure()
	var stale *materialdigest.StaleError
	if stage != proofStageLocalDigestStale || !errors.As(cause, &stale) || stale.Path != "master.key" || stale.Limit != 45*time.Second {
		t.Fatalf("stage %q cause %v, want %s with the entry", stage, cause, proofStageLocalDigestStale)
	}
	if s := cache.Stats(); s.Reads != 1 {
		t.Fatalf("the stale digest was re-read inline: %+v", s)
	}

	// The same file under a link is refused, as without the cache.
	if err := os.Symlink(dataDir, filepath.Join(dataDir, "via")); err != nil {
		t.Fatal(err)
	}
	ctx, _ = proofContext(t, cache)
	if err := verifyReceivedMaterial(ctx, filepath.Join(dataDir, "via", "master.key"), digest, int64(len(body))); err == nil {
		t.Fatal("a path through a link was accepted")
	}

	// Rewritten: a finding (not ready), not a hit.
	tampered := []byte("master secret BYTES")
	awaitLaterFileTick(t, filepath.Join(dataDir, "master.key"))
	if err := os.WriteFile(filepath.Join(dataDir, "master.key"), tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Minute)
	ctx, _ = proofContext(t, cache)
	err = verifyRootMaterial(ctx, root, "master.key", digest, int64(len(body)))
	if err == nil || materialDigestNoVerdict(err) {
		t.Fatalf("rewritten consumer path: %v, want a finding", err)
	}
	if ready, perr := materialReadinessFailure(t.Context(), err); ready || perr != nil {
		t.Fatalf("a rewritten file left the proof unanswered: %v %v", ready, perr)
	}

	// Missing: os.ErrNotExist, which the installed check reads as not
	// installed yet.
	if err := os.Remove(filepath.Join(dataDir, "master.key")); err != nil {
		t.Fatal(err)
	}
	ctx, _ = proofContext(t, cache)
	if err := verifyRootMaterial(ctx, root, "master.key", digest, int64(len(body))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing consumer path: %v, want not exist", err)
	}

	// Changed while its digest is taken, or a stopped cache: no answer.
	for _, cause := range []error{materialdigest.ErrChanged, materialdigest.ErrClosed} {
		verdict := cachedMaterialVerdict(t.Context(), materialdigest.Result{}, cause, digest, errors.New("differs"))
		if _, perr := materialReadinessFailure(t.Context(), verdict); !errors.Is(perr, context.DeadlineExceeded) {
			t.Fatalf("%v: %v, want no answer", cause, perr)
		}
	}
	if err := os.WriteFile(filepath.Join(dataDir, "master.key"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	cache.Close()
	ctx, _ = proofContext(t, cache)
	err = verifyRootMaterial(ctx, root, "master.key", digest, int64(len(body)))
	if _, perr := materialReadinessFailure(t.Context(), err); !errors.Is(perr, context.DeadlineExceeded) {
		t.Fatalf("a stopped cache: %v (%v), want no answer", err, perr)
	}
}

// A file the admission set does not list is read by the proof itself, in
// its own context, uncached.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestProofKeyOutsideTheAdmissionSetIsReadUncached$'
func TestProofKeyOutsideTheAdmissionSetIsReadUncached(t *testing.T) {
	clock := &materialTestClock{now: time.Now().Add(time.Minute)}
	cache, dataDir, _, _ := newProofDigestCache(t, clock)
	body := []byte("not listed")
	if err := os.WriteFile(filepath.Join(dataDir, "other"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for range 2 {
		ctx, _ := proofContext(t, cache)
		if err := verifyRootMaterial(ctx, root, "other", materialTestDigest(body), int64(len(body))); err != nil {
			t.Fatal(err)
		}
	}
	if s := cache.Stats(); s.Reads != 0 || s.Entries != 0 {
		t.Fatalf("an unlisted key went through the cache: %+v", s)
	}
}

// The cache belongs to the member's material service, not to the proof: an
// invalidated proof leaves it as it was; a new material service replaces
// (and closes) it; the old service stopping after the new one took over
// leaves the App on the new cache; the current one stopping clears it.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestDigestCacheBelongsToTheMaterialService$'
func TestDigestCacheBelongsToTheMaterialService(t *testing.T) {
	dataDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	replicas := filepath.Join(dataDir, materialCopiesDirectory)
	if err := os.MkdirAll(replicas, 0o700); err != nil {
		t.Fatal(err)
	}
	body := []byte("trust root")
	if err := os.WriteFile(filepath.Join(dataDir, "master.key"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	receiver := func() *materialReceiver {
		r, err := newMaterialReceiver(replicas, 7)
		if err != nil {
			t.Fatal(err)
		}
		r.SetDigests(newMaterialDigestCache(r, nil, materialProofTimingFor(storagetier.Standard)))
		if r.Digests() == nil {
			t.Fatal("no cache for the member's receiver")
		}
		t.Cleanup(r.Digests().Close)
		return r
	}
	first := receiver()
	a := &App{cfg: Config{DataDir: dataDir}}
	a.adoptMaterialDigests(first)
	e := newMaterialEligibility(time.Now, func(context.Context) (bool, error) { return true, nil }, materialReproofInterval)
	a.materialEligibility = e
	cache := a.materials.Digests.Load()
	cache.Admit(cache.BeginAdmission(), map[string]int64{"master.key": int64(len(body))})
	if _, err := cache.Digest(t.Context(), "master.key", int64(len(body))); err != nil {
		t.Fatal(err)
	}
	a.invalidateCandidateMaterialEligibility(closeOriginRegistered)
	if a.materials.Digests.Load() != cache || cache.Stats().Entries != 1 {
		t.Fatalf("invalidation touched the cache: %+v", cache.Stats())
	}
	second := receiver()
	a.adoptMaterialDigests(second)
	if a.materials.Digests.Load() != second.Digests() || cache.Stats().Entries != 0 {
		t.Fatalf("a new material service did not replace and close the old cache: %+v", cache.Stats())
	}
	if _, err := cache.Digest(t.Context(), "master.key", int64(len(body))); !errors.Is(err, materialdigest.ErrClosed) {
		t.Fatalf("the old cache answered: %v", err)
	}
	a.releaseMaterialDigests(&enrollmentServer{materialReceiver: first})
	if a.materials.Digests.Load() != second.Digests() {
		t.Fatal("the old service's stop cleared the new session's cache")
	}
	a.releaseMaterialDigests(&enrollmentServer{materialReceiver: second})
	if a.materials.Digests.Load() != nil {
		t.Fatal("the current service's stop left its cache in place")
	}
	if _, err := second.Digests().Digest(t.Context(), "master.key", int64(len(body))); !errors.Is(err, materialdigest.ErrClosed) {
		t.Fatalf("the stopped cache answered: %v", err)
	}
}

// scriptedFiles is the trust-root set of the renewal-time model below: two
// large agent overrides and a host-key file, scaled down by ten.
var scriptedFiles = map[string]int{"agent-a": 4 << 20, "agent-b": 4 << 20, "ssh-hostkeys.json": 54 << 10}

// cachedRenewals runs renewals on a fake clock at timing, each taking the
// grants plus the time to read what this renewal read: readPasses passes
// over the trust-root files without a cache, or what the cache read. The
// rate is set so that a renewal without a cache takes uncached (12.5 s on
// standard and 16 s on slow storage are the measured and projected cases).
// The refresher's re-reads happen outside renewals, so the model leaves it
// out and lifts the 3W limit. It returns how many renewals ended below the
// margin, and the bytes renewals read after the first.
func cachedRenewals(t *testing.T, timing materialProofTiming, cycles int, uncached time.Duration, withCache bool) (int, int64) {
	t.Helper()
	const grants, readPasses = 800 * time.Millisecond, 5
	dataDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	keys := map[string]int64{}
	for name, size := range scriptedFiles {
		if err := os.WriteFile(filepath.Join(dataDir, name), bytes.Repeat([]byte(name[:1]), size), 0o600); err != nil {
			t.Fatal(err)
		}
		total += int64(size)
		keys[name] = int64(size)
	}
	perByte := float64(uncached-grants) / float64(readPasses*total)
	clock := &materialTestClock{now: time.Now().Add(time.Minute)}
	cache, err := materialdigest.New(dataDir, materialdigest.Options{
		Window: timing.Window(), Renewal: timing.Cadence(), Now: clock.Now,
		StaleAfter: 1 << 62, WarnAfter: 1 << 62,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cache.Close)
	cache.Admit(cache.BeginAdmission(), keys)
	var mu sync.Mutex
	dropped, checked := 0, 0
	var laterRead int64
	var e *materialEligibility
	e = newMaterialEligibility(clock.Now, func(context.Context) (bool, error) {
		read := int64(readPasses) * total
		if withCache {
			before := cache.Stats().ReadBytes
			ctx := withMaterialDigests(t.Context(), cache)
			for range readPasses {
				for name, size := range scriptedFiles {
					if _, cached, err := cachedMaterialDigest(ctx, filepath.Join(dataDir, name), int64(size)); !cached || err != nil {
						t.Errorf("digest %s: cached=%v %v", name, cached, err)
					}
				}
			}
			read = cache.Stats().ReadBytes - before
		}
		clock.Advance(grants + time.Duration(perByte*float64(read)))
		mu.Lock()
		defer mu.Unlock()
		if checked > 0 {
			laterRead += read
			if ready, _, _ := e.Readiness(); !ready {
				dropped++
			}
		}
		checked++
		return true, nil
	}, materialReproofInterval)
	e.SetProofTiming(timing)
	for range cycles {
		if ready, _ := e.Reprove(t.Context()); ready {
			clock.Advance(e.SuccessRest())
		} else {
			clock.Advance(e.Interval())
		}
	}
	return dropped, laterRead
}

// Renewals that read every trust-root file in full (12.5 s on standard,
// 16 s on slow storage) drop readiness; with the digest cache, the same
// files unchanged, 300 cycles never do and read no byte after the first
// (ADR 0109 decision 10, amendment of 2026-12-12). The first renewal reads
// everything and is not checked: there is no earlier proof to keep.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestDigestCacheKeepsRenewalsInsideTheMargin$'
func TestDigestCacheKeepsRenewalsInsideTheMargin(t *testing.T) {
	for _, tc := range []struct {
		tier     storagetier.Tier
		uncached time.Duration
	}{
		{storagetier.Standard, 12500 * time.Millisecond},
		{storagetier.Tier("slow-storage@170ms"), 16 * time.Second},
	} {
		t.Run(string(tc.tier), func(t *testing.T) {
			timing := materialProofTimingFor(tc.tier)
			if dropped, _ := cachedRenewals(t, timing, 20, tc.uncached, false); dropped == 0 {
				t.Fatalf("renewals of %s without a cache never dropped readiness; the model does not reproduce GWKS-707", tc.uncached)
			}
			dropped, read := cachedRenewals(t, timing, 300, tc.uncached, true)
			if dropped != 0 || read != 0 {
				t.Fatalf("with the digest cache %d of 300 renewals ended below the margin, %d bytes read after the first", dropped, read)
			}
		})
	}
}

// The member's health answer carries material_digests while the cache is
// behind: BEHIND past 2.5W, STALE past 3W with the same since, gone again
// once the entry is re-read; nil with no cache.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestMemberHealthCarriesTheMaterialDigestWarning$'
func TestMemberHealthCarriesTheMaterialDigestWarning(t *testing.T) {
	a := &App{}
	if got := a.materialDigestsAnswer(); got != nil {
		t.Fatalf("no cache: %+v", got)
	}
	clock := &materialTestClock{now: time.Now().Add(time.Minute)}
	cache, _, body, digest := newProofDigestCache(t, clock)
	cache.Admit(cache.BeginAdmission(), map[string]int64{"master.key": int64(len(body))})
	a.materials.Digests.Store(cache)
	if r, err := cache.Digest(t.Context(), "master.key", int64(len(body))); err != nil || r.Digest != digest {
		t.Fatalf("digest: %+v %v", r, err)
	}
	if got := a.materialDigestsAnswer(); got != nil {
		t.Fatalf("fresh: %+v", got)
	}
	clock.Advance(38 * time.Second) // past 2.5W = 37.5 s
	behind := a.materialDigestsAnswer()
	if behind == nil || behind.Code != messages.ErrorClusterMaterialDigestsBehind || behind.OldestAgeMS != 38000 || behind.WarnMS != 37500 || behind.LimitMS != 45000 ||
		behind.Entries != 1 || behind.Bytes != int64(len(body)) || !behind.Since.Equal(clock.Now().UTC()) {
		t.Fatalf("past 2.5W: %+v", behind)
	}
	clock.Advance(8 * time.Second) // past 3W = 45 s
	stale := a.materialDigestsAnswer()
	if stale == nil || stale.Code != messages.ErrorClusterMaterialDigestsStale || stale.OldestAgeMS != 46000 || !stale.Since.Equal(behind.Since) {
		t.Fatalf("past 3W: %+v", stale)
	}
	// A HEAD probe re-reads a stale entry (the refresher would too).
	if r, err := cache.Probe(t.Context(), "master.key", int64(len(body)), materialReproofInterval); err != nil || r.ReadBytes == 0 {
		t.Fatalf("re-read: %+v %v", r, err)
	}
	if got := a.materialDigestsAnswer(); got != nil {
		t.Fatalf("after the re-read: %+v", got)
	}
}
