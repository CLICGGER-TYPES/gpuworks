//go:build linux && dqlite

package materials

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/batch"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// After a successful derivation a member removes the data-class files no row
// names any longer (ADR 0148 decision 4). Only final, content-named files are
// candidates: an offline image blob <sha256>.tar, a model logo
// <sha256>.<ext>, a published benchmark detail, a marketplace original <sha256>. Stages, temporaries, files a
// row names however wrong the row is, uploaded tokenizers and catalog
// packages are never removed here.

// materialSweepClasses are the classes whose consumer files the sweep looks
// at, each with the rule that says a name is a final, content-named file
// and answers the key its name carries.
var materialSweepClasses = []struct {
	class MaterialClass
	key   func(name string) (string, bool)
}{
	{MaterialOfflineImage, func(name string) (string, bool) {
		digest, ok := strings.CutSuffix(name, ".tar")
		return digest, ok && ValidDigest(digest)
	}},
	{MaterialModelLogo, materialmodel.ModelLogoDigest},
	{MaterialBenchmarkDetail, publishedDetailDigest},
	{MaterialBatchFile, batch.SegmentFileDigest},
	{MaterialCatalogOriginal, func(name string) (string, bool) { return name, ValidDigest(name) }},
}

// materialSweptConsumerKey answers the key a swept consumer file's name
// carries, by its path relative to the data directory.
func materialSweptConsumerKey(name string) (string, bool) {
	dir, base := path.Split(name)
	for _, swept := range materialSweepClasses {
		if classDir, ok := memberdata.ClassDir(swept.class); ok && classDir == path.Clean(dir) {
			return swept.key(base)
		}
	}
	return "", false
}

// materialSweepCandidates lists the final files under the swept classes'
// directories that wanted neither wants nor names, by path relative to the
// data directory.
func materialSweepCandidates(data *os.Root, wanted Wanted) ([]materialsync.Candidate, error) {
	keep := make(map[string]bool, len(wanted.Items)+len(wanted.Named))
	for _, item := range wanted.Items {
		keep[item.Path] = true
	}
	for _, name := range wanted.Named {
		keep[name] = true
	}
	var candidates []materialsync.Candidate
	for _, swept := range materialSweepClasses {
		dir, ok := memberdata.ClassDir(swept.class)
		if !ok {
			return nil, fmt.Errorf("material class %s has no directory to sweep", swept.class)
		}
		entries, err := fsReadDir(data, dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			name := path.Join(dir, entry.Name())
			if _, final := swept.key(entry.Name()); !entry.Type().IsRegular() || !final || keep[name] {
				continue
			}
			// The class's own registered path must cover it: a tokenizer
			// lives in the detail directory but is another class.
			if p, ok := memberdata.Lookup(name); !ok || p.Kind != memberdata.KindMaterial || p.Class != swept.class {
				continue
			}
			info, err := entry.Info()
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			candidates = append(candidates, materialsync.Candidate{Path: name, ModTime: info.ModTime(), Data: true})
		}
	}
	return candidates, nil
}

// fsReadDir reads one directory below root.
func fsReadDir(root *os.Root, dir string) ([]os.DirEntry, error) {
	f, err := root.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

// sweepMaterials removes the candidates the sweep decides on, after checking
// each against a fresh derivation: a path or key a row names by then stays,
// and a fresh derivation that fails removes nothing. With copies it sweeps
// this member's canonical copies too, forgetting its index rows of the
// copies before it removes them. It answers the paths removed.
func (c *Completion) sweepMaterials(ctx context.Context, st materialmodel.Repo, dataDir string, wanted Wanted, now time.Time, copies *CopySweep) ([]string, error) {
	return c.sweepWith(ctx, st, dataDir, wanted, now, copies, false)
}

// sweepCanonicalCopies is the first cleanup of a process, run before the
// holder routes open (ADR 0148 decision 1): it removes only the canonical
// copies no member may read, which the cleanup removes at once, with their
// index rows. It leaves the consumer files and the data candidates, with
// their two derivations and grace, to the completion's cleanup, and counts
// as no derivation of theirs.
func (c *Completion) sweepCanonicalCopies(ctx context.Context, st materialmodel.Repo, dataDir string, wanted Wanted, now time.Time, copies *CopySweep) ([]string, error) {
	if copies == nil {
		return nil, errors.New("the canonical copies are swept only on a member that serves them")
	}
	return c.sweepWith(ctx, st, dataDir, wanted, now, copies, true)
}

func (c *Completion) sweepWith(ctx context.Context, st materialmodel.Repo, dataDir string, wanted Wanted, now time.Time, copies *CopySweep, copiesOnly bool) ([]string, error) {
	data, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil, err
	}
	defer data.Close()
	var candidates []materialsync.Candidate
	if !copiesOnly {
		if candidates, err = materialSweepCandidates(data, wanted); err != nil {
			return nil, err
		}
	}
	var keep func(string, time.Time) bool
	// secret are the master key and member identity digests the publications,
	// transits, revoked manifests, local secret files, peer-private index rows
	// and PEM private key copies identify: never a data candidate, so a copy
	// of one goes at once whatever names it (ADR 0148 decision 4).
	var secret map[string]bool
	var legacyPeerPrivateRows []materialmodel.MaterialReplica
	if copies != nil {
		kept, keptByTrustRoot, err := copies.keep(ctx, st, dataDir, wanted)
		if err != nil {
			return nil, fmt.Errorf("read the published material manifests: %w", err)
		}
		localSecrets, err := localSecretDigests(data)
		if err != nil {
			return nil, fmt.Errorf("inspect local secret materials: %w", err)
		}
		nonCanonical, err := st.LegacyNonCanonicalMaterialReplicas(ctx)
		if err != nil {
			return nil, fmt.Errorf("read legacy material replica index rows: %w", err)
		}
		for _, row := range nonCanonical {
			if isPeerPrivateMaterialPath(row.Path) {
				legacyPeerPrivateRows = append(legacyPeerPrivateRows, row)
				if ValidDigest(row.Digest) {
					localSecrets[row.Digest] = true
				}
			}
		}
		copies.holders.recordKnownSecrets(localSecrets)
		secret = copies.holders.secretDigests(now)
		keep = func(digest string, at time.Time) bool { return !secret[digest] && kept(digest, at) }
		found, err := materialCopyCandidates(
			data,
			func(digest string) bool { return keep(digest, now) },
			func(digest string) bool {
				return !secret[digest] && (c.derivedKey(digest) || copies.holders.keptCopy(digest))
			},
			func(digest string) bool { return keptByTrustRoot(digest, now) },
			func(digest string) {
				secret[digest] = true
				copies.holders.recordKnownSecrets(map[string]bool{digest: true})
			},
		)
		if err != nil {
			return nil, err
		}
		peerPrivateFiles, err := peerPrivateCopyCandidates(data)
		if err != nil {
			return nil, err
		}
		still := make(map[string]bool, len(wanted.Items)+len(found))
		for _, item := range wanted.Items {
			still[item.Key] = true
		}
		for _, candidate := range found {
			if digest, ok := materialCopyDigest(candidate.Path); ok && !secret[digest] {
				still[digest] = true
			}
		}
		c.keepDerivedKeys(still)
		copies.holders.keepKeptCopies(still)
		candidates = append(candidates, found...)
		candidates = append(candidates, peerPrivateFiles...)
	}
	var decided []string
	if copiesOnly {
		for _, candidate := range candidates {
			if !candidate.Data {
				decided = append(decided, candidate.Path)
			}
		}
	} else {
		decided = c.sweep.Decide(now, c.fullInterval(), candidates)
	}
	allSecretDigests := make([]string, 0, len(secret))
	for digest := range secret {
		if ValidDigest(digest) {
			allSecretDigests = append(allSecretDigests, digest)
		}
	}
	if len(decided) == 0 {
		if copies != nil && (len(legacyPeerPrivateRows) > 0 || (copiesOnly && len(allSecretDigests) > 0)) {
			hasSecretRows := len(legacyPeerPrivateRows) > 0
			if !hasSecretRows && len(allSecretDigests) > 0 {
				var checkErr error
				hasSecretRows, checkErr = st.AnyMaterialReplicasForDigests(ctx, allSecretDigests)
				if checkErr != nil {
					return nil, fmt.Errorf("check secret material replica index rows: %w", checkErr)
				}
			}
			if hasSecretRows {
				if err := st.ForgetSecretMaterialReplicas(ctx, allSecretDigests, legacyPeerPrivateRows); err != nil {
					return nil, fmt.Errorf("forget legacy secret material replica rows: %w", err)
				}
				c.unmarkIndexed(allSecretDigests)
			}
		}
		return nil, nil
	}
	// Check removals against a fresh read-only transaction before deleting,
	// reading only rows added or updated since wanted was derived instead of
	// re-deriving every table (ADR 0148 decision 4). Secret copies and legacy
	// peer-private replica files are never saved by data rows.
	needsRowCheck := false
	for _, name := range decided {
		if digest, isCopy := materialCopyDigest(name); isCopy {
			if !secret[digest] {
				needsRowCheck = true
				break
			}
			continue
		}
		if !strings.HasPrefix(name, CopiesDirectory+"/") {
			needsRowCheck = true
			break
		}
	}
	var named map[string]bool
	if needsRowCheck {
		var checkErr error
		named, checkErr = c.checkRemovalsAgainstRows(ctx, st, wanted, decided)
		if checkErr != nil {
			return nil, fmt.Errorf("check removals against the rows: %w", checkErr)
		}
	}
	// A copy stays when a row names its key by now, when it is kept, or when
	// a push held it for a majority write since this cleanup began: that
	// writer counts this member as holding it.
	stays := func(digest string) bool {
		return !secret[digest] && (named[digest] || keep(digest, time.Now()) || copies.holders.heldSince(digest, now))
	}
	var files, peerPrivateReplicaFiles, copyPaths, copyDigests, secretCopyDigests []string
	// The canonical copy of a consumer file this cleanup removes stays until
	// the next cleanup: a writer that reused that file and commits its row
	// after the fresh read above gets it back from this copy at the next
	// completion, and the next cleanup checks the copy against the rows
	// again.
	consumerGoes := map[string]bool{}
	for _, name := range decided {
		if _, isCopy := materialCopyDigest(name); !isCopy && !named[name] {
			if strings.HasPrefix(name, CopiesDirectory+"/") {
				peerPrivateReplicaFiles = append(peerPrivateReplicaFiles, name)
				continue
			}
			files = append(files, name)
			if key, ok := materialSweptConsumerKey(name); ok {
				consumerGoes[key] = true
			}
		}
	}
	for _, name := range decided {
		if digest, isCopy := materialCopyDigest(name); isCopy && !stays(digest) && (secret[digest] || !consumerGoes[digest]) {
			copyPaths = append(copyPaths, name)
			if secret[digest] {
				secretCopyDigests = append(secretCopyDigests, digest)
			} else {
				copyDigests = append(copyDigests, digest)
			}
		}
	}
	var errs []error
	if copies != nil {
		toForgetSecrets := secretCopyDigests
		needSecretForget := len(secretCopyDigests) > 0 || len(legacyPeerPrivateRows) > 0
		if copiesOnly && len(allSecretDigests) > 0 {
			toForgetSecrets = allSecretDigests
			if !needSecretForget {
				hasSecretRows, checkErr := st.AnyMaterialReplicasForDigests(ctx, allSecretDigests)
				if checkErr != nil {
					errs = append(errs, fmt.Errorf("check secret material replica index rows: %w", checkErr))
					copyPaths = nil
					peerPrivateReplicaFiles = nil
				} else {
					needSecretForget = hasSecretRows
				}
			}
		}
		if needSecretForget && len(errs) == 0 {
			err := st.ForgetSecretMaterialReplicas(ctx, toForgetSecrets, legacyPeerPrivateRows)
			c.unmarkIndexed(toForgetSecrets)
			if err != nil {
				errs = append(errs, fmt.Errorf("forget secret material replica rows: %w", err))
				copyPaths = nil
				peerPrivateReplicaFiles = nil
			}
		}
	}
	if len(copyDigests) > 0 && len(errs) == 0 {
		err := st.ForgetLocalMaterialCopies(ctx, copies.self, copyDigests)
		// Rows forgotten or not, the completion writes a row again for a
		// copy that stays.
		c.unmarkIndexed(copyDigests)
		if err != nil {
			// A copy stays while its index row may: removed only after it.
			errs = append(errs, fmt.Errorf("forget this member's index rows of material copies: %w", err))
			copyPaths = nil
		}
	}
	var removed []string
	for _, name := range files {
		if err := data.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, name)
	}
	for _, name := range peerPrivateReplicaFiles {
		if err := data.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, name)
	}
	for _, name := range copyPaths {
		if digest, _ := materialCopyDigest(name); stays(digest) {
			continue
		}
		if err := data.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, name)
	}
	c.sweep.Removed(removed)
	return removed, errors.Join(errs...)
}
