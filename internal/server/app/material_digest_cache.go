//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/materialdigest"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The member's digest cache of trust-root files (ADR 0109 decision 10,
// amendment of 2026-12-12). One belongs to the material receiver of a
// session's material service: created with it, closed when the service
// stops. The App holds a pointer to the current session's cache, which each
// proof loads afresh; the holder's HEAD probe uses its receiver's. Receivers
// made for one task (a join's staging, replication, a restart check) have
// none and read every file.

// materialDigestsKey carries the proof's cache to the functions that hash
// trust-root files.
type materialDigestsKey struct{}

func withMaterialDigests(ctx context.Context, cache *materialdigest.Cache) context.Context {
	if cache == nil {
		return ctx
	}
	return context.WithValue(ctx, materialDigestsKey{}, cache)
}

// newMaterialDigestCache is the cache of the receiver's data directory,
// timed by this process's proof timing. Nil when the directory cannot be
// opened or the platform has no cache: every use then reads.
func newMaterialDigestCache(receiver *materialReceiver, log *slog.Logger) *materialdigest.Cache {
	if receiver == nil || filepath.Base(receiver.root) != materialCopiesDirectory {
		return nil
	}
	root, err := filepath.EvalSymlinks(filepath.Dir(receiver.root))
	if err != nil {
		return nil
	}
	if log == nil {
		log = slog.Default()
	}
	timing := processMaterialProofTiming()
	window := timing.window()
	cache, err := materialdigest.New(root, materialdigest.Options{
		Window: window, Renewal: timing.cadence(),
		StaleAfter: 3 * window, WarnAfter: window * 5 / 2,
		MaxBytes: maxMaterialReplicaBytes,
		Notify:   func(h materialdigest.Health) { logMaterialDigestHealth(log, h) },
	})
	if err != nil {
		if !errors.Is(err, materialdigest.ErrUnsupported) {
			log.Warn("material digest cache unavailable; every proof reads the trust-root files", "err", err)
		}
		return nil
	}
	return cache
}

// installMaterialService makes receiver's material service the one this
// App's proof, holder routes and healthz use: its holder state first, then
// its digest cache, whose admission reads that holder state. Every place a
// member App takes a receiver installs both together, so the two never name
// different services. A business generation installs nothing: it reads the
// closed member's, lent to it.
func (a *App) installMaterialService(receiver *materialReceiver) {
	if receiver == nil || (a.ha != nil && a.ha.generation()) {
		return
	}
	receiver.mu.Lock()
	receiver.repairs = &a.materialReplicas
	receiver.mu.Unlock()
	a.materialHolders.Store(receiver.holders)
	a.adoptMaterialDigests(receiver)
}

// adoptMaterialDigests makes receiver's cache the one the proof uses and
// starts its refresher, whose first act is to read the publications for its
// admission set and prefetch them. A replaced cache is closed: its material
// service is gone.
func (a *App) adoptMaterialDigests(receiver *materialReceiver) {
	if receiver == nil || receiver.digests == nil {
		return
	}
	cache := receiver.digests
	if old := a.materialDigests.Swap(cache); old != nil && old != cache {
		old.Close()
	}
	cache.Start(func(ctx context.Context) error {
		if a.store == nil {
			return errors.New("material digest admission requires a store")
		}
		bundle, err := readEnrollmentBundle(a.cfg.DataDir, false)
		if err != nil {
			return err
		}
		if bundle == nil {
			return errors.New("material digest admission requires this member's enrollment")
		}
		return admitMaterialDigests(ctx, a.store, a.currentMaterialHolders(), cache, bundle.info.ClusterID)
	})
}

// releaseMaterialDigests stops the cache of a material service that has
// stopped. The App's pointer is cleared only while it still names that
// cache: a later session that already put its own there keeps it.
func (a *App) releaseMaterialDigests(server *enrollmentServer) {
	if server == nil || server.materialReceiver == nil || server.materialReceiver.digests == nil {
		return
	}
	cache := server.materialReceiver.digests
	a.materialDigests.CompareAndSwap(cache, nil)
	cache.Close()
}

// currentMaterialDigests is the cache the proof and the health answer use.
// A business generation reads the closed member's pointer, lent to it
// (memberMaterialPointers): the cache belongs to the closed member's
// material service, which may replace it while the generation serves, and
// the generation's healthz answers from whatever cache that service holds
// now. A cache that was closed while a pointer still named it is treated as
// no cache. Its service has stopped, and it would give every local check
// no verdict while the health answer read OK. The owner's pointer is then
// cleared, so proofs read the trust-root files uncached until a new
// service adopts its own cache.
func (a *App) currentMaterialDigests() *materialdigest.Cache {
	if lent := a.lentMaterial.digests; lent != nil {
		// A generation reads the closed member's pointer and never writes
		// it: the owner clears its own on release.
		if cache := lent.Load(); cache != nil && !cache.Closed() {
			return cache
		}
		return nil
	}
	cache := a.materialDigests.Load()
	if cache == nil || !cache.Closed() {
		return cache
	}
	if a.materialDigests.CompareAndSwap(cache, nil) && a.log != nil {
		a.log.Warn("material digest cache stopped with its service; proofs read the trust-root files uncached until a new service starts")
	}
	return nil
}

// materialManifestReader is the store read the admission set comes from.
type materialManifestReader interface {
	AdmittedMaterialManifests(ctx context.Context, clusterID string) ([]store.MaterialManifestRecord, error)
}

// admitMaterialDigests replaces cache's admission set with the trust-root
// entries of the current publications, every source's (this member's own
// included), and of the recent manifests holders keeps (ADR 0148 decision
// 1). The read is numbered before it starts, so a slower, earlier read
// never replaces a newer one; the publishers' recorded times are never
// compared.
func admitMaterialDigests(ctx context.Context, st materialManifestReader, holders *materialHolders, cache *materialdigest.Cache, clusterID string) error {
	if st == nil || cache == nil || clusterID == "" {
		return errors.New("material digest admission requires a store, a cache and a cluster")
	}
	seq := cache.BeginAdmission()
	pointers, err := st.AdmittedMaterialManifests(ctx, clusterID)
	if err != nil {
		return err
	}
	if holders != nil {
		pointers = append(pointers, holders.recentOf(pointers)...)
	}
	cache.Admit(seq, materialDigestKeys(cache.Root(), clusterID, pointers))
	return nil
}

// materialDigestKeys lists the files below root the manifests pointers name
// that a proof or a holder probe reads: the consumer path of each trust-root
// file this member installs or checks, and the canonical copy of each one it
// keeps a copy of, with their lengths. A manifest is parsed as the proof
// parses it (the current version only, trust-root classes only); each entry
// is then filtered by its class's tier once more. A manifest this member
// has no valid copy of, or of another version, contributes nothing: its
// files are then read on each use, like the data tier.
//
// A key two manifests list with different lengths (two sources publishing
// one consumer path with different files) is left out rather than picked by
// map order: its length, and so its admission, would otherwise flip from
// one proof to the next. Left out, it is read on each use like the data
// tier, and installed_paths judges the conflict as without a cache.
func materialDigestKeys(root, clusterID string, pointers []store.MaterialManifestRecord) map[string]int64 {
	keys := map[string]int64{}
	conflicts := map[string]bool{}
	add := func(key string, size int64) {
		if seen, ok := keys[key]; ok && seen != size {
			conflicts[key] = true
		}
		keys[key] = size
	}
	copies := &materialReceiver{root: filepath.Join(root, materialCopiesDirectory)}
	for _, pointer := range pointers {
		if !validMaterialDigest(pointer.Digest) || pointer.Bytes <= 0 || pointer.Bytes > maxMaterialManifestBytes {
			continue
		}
		raw, ok := readVerifiedMaterialCopy(copies, pointer.Digest, pointer.Bytes)
		if !ok {
			continue
		}
		manifest, err := parseMaterialManifest(raw, store.ClusterIdentity{ClusterID: clusterID}, uint64(pointer.SourceMemberID), pointer.SourceKey)
		if err != nil {
			continue
		}
		for _, file := range manifest.Files {
			if tier, _ := memberdata.TierOf(file.Class); tier != memberdata.TierTrustRoot || !validMaterialDigest(file.SHA256) {
				continue
			}
			switch receive, _ := memberdata.ReceiveOf(file.Class); receive {
			case memberdata.ReceiveCheckOnly, memberdata.ReceiveFile:
				if validMaterialConsumerPath(file.Class, file.Path) {
					add(path.Clean(file.Path), file.Bytes)
				}
			}
		}
		for _, file := range copiedMaterialFiles(manifest) {
			if tier, _ := memberdata.TierOf(file.Class); tier != memberdata.TierTrustRoot || !validMaterialDigest(file.SHA256) {
				continue
			}
			add(path.Join(materialCopiesDirectory, file.SHA256[:2], file.SHA256), file.Bytes)
		}
	}
	for key := range conflicts {
		delete(keys, key)
	}
	return keys
}

// cachedMaterialDigest digests the file at path through the proof's cache.
// cached is false when ctx carries none, path is not below the cache's data
// directory, or the file is not an admitted trust-root entry: the caller
// then reads the file itself, in its own context, as without a cache.
func cachedMaterialDigest(ctx context.Context, path string, size int64) (result materialdigest.Result, cached bool, err error) {
	cache, found := ctx.Value(materialDigestsKey{}).(*materialdigest.Cache)
	if !found || cache == nil {
		return materialdigest.Result{}, false, nil
	}
	rel, err := filepath.Rel(cache.Root(), path)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return materialdigest.Result{}, false, nil
	}
	result, err = cache.Digest(ctx, filepath.ToSlash(rel), size)
	if errors.Is(err, materialdigest.ErrNotAdmitted) {
		return materialdigest.Result{}, false, nil
	}
	return result, true, err
}

// materialDigestNoVerdict reports a cached digest that compared nothing: the
// file changed while it was read, the digest is older than 3W and the
// refresher has not re-read it, or the cache stopped with its service. The
// proof has no answer (store.ProofUnanswered, carried under decision 11).
func materialDigestNoVerdict(err error) bool {
	return errors.Is(err, materialdigest.ErrChanged) || errors.Is(err, materialdigest.ErrStale) ||
		errors.Is(err, materialdigest.ErrClosed) || errors.Is(err, materialdigest.ErrPending)
}

// cachedMaterialVerdict turns a cached digest into the verdict the
// uncached check gives: missing stays os.ErrNotExist, no verdict is no
// answer (a stale digest names its own proof stage), and a link, a special
// file, another length or other bytes are differs.
func cachedMaterialVerdict(ctx context.Context, result materialdigest.Result, err error, digest string, differs error) error {
	var stale *materialdigest.StaleError
	switch {
	case err == nil && result.Digest == digest:
		return nil
	case err == nil:
		return differs
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, os.ErrNotExist):
		return err
	case errors.As(err, &stale):
		recordCandidateProofStage(ctx, proofStageLocalDigestStale, err)
		return fmt.Errorf("material digest is past its limit: %w", err)
	case materialDigestNoVerdict(err):
		return fmt.Errorf("material digest gave no verdict: %w", err)
	case errors.Is(err, materialdigest.ErrNotRegular), errors.Is(err, materialdigest.ErrSizeDiffers):
		return differs
	}
	return err
}

// materialDigestHealthCode is the warning code of a cache behind: nil while
// it keeps up.
func materialDigestHealthCode(h materialdigest.Health) string {
	switch h.State {
	case materialdigest.HealthBehind:
		return messages.ErrorClusterMaterialDigestsBehind
	case materialdigest.HealthStale:
		return messages.ErrorClusterMaterialDigestsStale
	}
	return ""
}

func logMaterialDigestHealth(log *slog.Logger, h materialdigest.Health) {
	code := materialDigestHealthCode(h)
	if code == "" {
		log.Info("material digests caught up", "entries", h.Entries, "read_bytes_per_s", h.ReadBytesPerSecond)
		return
	}
	log.Warn("material digests behind their window", "code", code,
		"oldest_age_ms", h.OldestAge.Milliseconds(), "warn_ms", h.Warn.Milliseconds(), "limit_ms", h.Limit.Milliseconds(),
		"entries", h.Entries, "bytes", h.Bytes, "read_bytes_per_s", h.ReadBytesPerSecond, "since", h.Since.UTC().Format(time.RFC3339))
}

// materialDigestsAnswer is the member's trust-root digest warning for its
// health answer: nil while the current cache keeps up, or with none.
func (a *App) materialDigestsAnswer() *dto.MemberMaterialDigests {
	cache := a.currentMaterialDigests()
	if cache == nil {
		return nil
	}
	h := cache.Health()
	code := materialDigestHealthCode(h)
	if code == "" {
		return nil
	}
	return &dto.MemberMaterialDigests{
		Code: code, OldestAgeMS: h.OldestAge.Milliseconds(), WarnMS: h.Warn.Milliseconds(), LimitMS: h.Limit.Milliseconds(),
		Entries: h.Entries, Bytes: h.Bytes, ReadBytesPerS: h.ReadBytesPerSecond, Since: h.Since.UTC(),
	}
}
