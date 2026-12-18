//go:build linux && dqlite

package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"syscall"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materialsync"
)

// materialConsumerState carries what one pass observed about item's consumer
// path and canonical copy without reading the file's bytes.
type materialConsumerState struct {
	facts   materialsync.Facts
	exists  bool
	fp      materialsync.FileFingerprint
	modTime time.Time
	verdict materialsync.ConsumerVerdict
}

func fileFingerprint(info os.FileInfo) (materialsync.FileFingerprint, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return materialsync.FileFingerprint{}, false
	}
	return materialsync.FileFingerprint{
		Dev:   uint64(st.Dev),
		Ino:   st.Ino,
		Size:  st.Size,
		Mtime: st.Mtim.Nano(),
		Ctime: st.Ctim.Nano(),
	}, true
}

// consumerSettled reports whether info/fp are both older than the active-write
// mtime grace window and past ConsumerRacyGranularity since ctime, so freshly
// written files (including those with backdated mtime from tar/cp -p/chtimes)
// are neither racily cached nor quarantined.
func consumerSettled(info os.FileInfo, fp materialsync.FileFingerprint, hasFP bool, started, settled time.Time) bool {
	if info == nil || info.ModTime().After(settled) {
		return false
	}
	if !hasFP || materialsync.IsRacyCtime(fp, started) {
		return false
	}
	return true
}

// inspectMaterialItem inspects item's consumer path (without following
// symlinks) and canonical copy, consulting cache to avoid re-hashing unchanged
// regular files across full sync passes (ADR 0148 decision 8).
func inspectMaterialItem(root string, data *os.Root, replicas string, item materialsync.Item, started, settled time.Time, cache *materialsync.ConsumerDigestCache) (materialConsumerState, error) {
	if !validMaterialDigest(item.Key) {
		return materialConsumerState{}, errors.New("the wanted item has no valid key")
	}
	if _, err := lexicalMaterialPath(root, filepath.FromSlash(item.Path)); err != nil {
		return materialConsumerState{}, err
	}
	cleanPath := path.Clean(item.Path)
	var state materialConsumerState
	if item.Class == MaterialCatalogPackage {
		if err := checkMaterialExistingParent(data, cleanPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return state, nil
			}
			return state, err
		}
		info, err := data.Lstat(cleanPath)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return state, err
		case !info.IsDir() || info.Mode()&os.ModeSymlink != 0:
			return state, errors.New("the catalog package path is not a directory")
		default:
			state.facts.AtConsumer = true
		}
		return state, nil
	}

	copyInfo, copyErr := os.Lstat(filepath.Join(replicas, item.Key[:2], item.Key))
	switch {
	case errors.Is(copyErr, os.ErrNotExist):
	case copyErr != nil:
		return state, copyErr
	default:
		state.facts.InCopy = copyInfo.Mode().IsRegular() &&
			copyInfo.Size() > 0 && copyInfo.Size() <= maxMaterialReplicaBytes &&
			(item.Bytes <= 0 || copyInfo.Size() == item.Bytes)
	}

	if err := checkMaterialExistingParent(data, cleanPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return state, nil
		}
		return state, err
	}
	info, err := data.Lstat(cleanPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return state, nil
	case err != nil:
		return state, err
	case !info.Mode().IsRegular():
		return state, errors.New("the material path is not a regular file")
	}

	fp, hasFP := fileFingerprint(info)
	state.exists = true
	state.fp = fp
	state.modTime = info.ModTime()

	sizeDiffers := (item.Bytes > 0 && info.Size() != item.Bytes) || info.Size() <= 0 || info.Size() > maxMaterialReplicaBytes
	if sizeDiffers {
		if !consumerSettled(info, fp, hasFP, started, settled) {
			return state, errMaterialConsumerWriting
		}
		state.facts.ConsumerDiffers = true
		state.verdict = materialsync.ConsumerMismatches
		return state, nil
	}

	if hasFP && cache != nil {
		switch cache.Lookup(cleanPath, item.Key, fp) {
		case materialsync.ConsumerMismatches:
			if !consumerSettled(info, fp, hasFP, started, settled) {
				return state, errMaterialConsumerWriting
			}
			state.facts.ConsumerDiffers = true
			state.verdict = materialsync.ConsumerMismatches
			return state, nil
		case materialsync.ConsumerMatches:
			state.facts.AtConsumer = true
			state.verdict = materialsync.ConsumerMatches
			return state, nil
		}
	}

	state.facts.AtConsumer = true
	state.verdict = materialsync.ConsumerUnknown
	return state, nil
}

// openPlainRegularConsumer opens cleanPath under data without following any
// symlink and verifies its opened file descriptor matches expectedFP when
// non-zero.
func openPlainRegularConsumer(data *os.Root, cleanPath string, expectedFP materialsync.FileFingerprint) (*os.File, os.FileInfo, error) {
	if err := checkMaterialExistingParent(data, cleanPath); err != nil {
		return nil, nil, err
	}
	f, err := data.OpenFile(cleanPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, nil, errors.New("the material path is not a regular file")
		}
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, errors.New("the material path is not a regular file")
	}
	if expectedFP != (materialsync.FileFingerprint{}) {
		fp, ok := fileFingerprint(info)
		if !ok || fp != expectedFP {
			_ = f.Close()
			return nil, nil, errMaterialConsumerWriting
		}
	}
	return f, info, nil
}

func hashConsumerFile(ctx context.Context, data *os.Root, cleanPath string, expectedFP materialsync.FileFingerprint, onHash func(string)) (string, os.FileInfo, materialsync.FileFingerprint, bool, error) {
	f, _, err := openPlainRegularConsumer(data, cleanPath, expectedFP)
	if err != nil {
		return "", nil, materialsync.FileFingerprint{}, false, err
	}
	if onHash != nil {
		onHash(cleanPath)
	}
	h := sha256.New()
	_, copyErr := io.Copy(h, materialContextReader{ctx, io.LimitReader(f, maxMaterialReplicaBytes+1)})
	closeErr := f.Close()
	if copyErr != nil {
		return "", nil, materialsync.FileFingerprint{}, false, copyErr
	}
	if closeErr != nil {
		return "", nil, materialsync.FileFingerprint{}, false, closeErr
	}
	afterInfo, err := data.Lstat(cleanPath)
	if err != nil {
		return "", nil, materialsync.FileFingerprint{}, false, err
	}
	afterFP, hasAfterFP := fileFingerprint(afterInfo)
	return hex.EncodeToString(h.Sum(nil)), afterInfo, afterFP, hasAfterFP, nil
}

// completeMaterialItem takes step for item and answers the path of this
// member's canonical copy of it, "" for a package, which has none.
func completeMaterialItem(
	ctx context.Context,
	root string,
	data *os.Root,
	receiver *materialReceiver,
	env materialCompletionIO,
	item materialsync.Item,
	state materialConsumerState,
	step materialsync.Step,
	started time.Time,
	settled time.Time,
	cache *materialsync.ConsumerDigestCache,
) (string, *materialQuarantined, error) {
	canonical := filepath.Join(receiver.root, item.Key[:2], item.Key)
	cleanPath := path.Clean(item.Path)
	if item.Class == MaterialCatalogPackage {
		if step == materialsync.StepNone {
			return "", nil, nil
		}
		if env.fetchPackage == nil {
			return "", nil, errors.New("this member cannot fetch catalog packages")
		}
		return "", nil, env.fetchPackage(ctx, item)
	}
	switch step {
	case materialsync.StepNone:
		if state.verdict == materialsync.ConsumerMatches {
			return canonical, nil, nil
		}
		digest, afterInfo, afterFP, hasAfterFP, err := hashConsumerFile(ctx, data, cleanPath, state.fp, env.onConsumerHash)
		if err != nil {
			return "", nil, err
		}
		if digest == item.Key {
			if cache != nil && hasAfterFP && afterFP == state.fp {
				cache.Record(cleanPath, item.Key, state.fp, materialsync.ConsumerMatches, started)
			}
			return canonical, nil, nil
		}
		if !consumerSettled(afterInfo, afterFP, hasAfterFP, started, settled) {
			return "", nil, errMaterialConsumerWriting
		}
		if cache != nil && afterFP == state.fp {
			cache.Record(cleanPath, item.Key, state.fp, materialsync.ConsumerMismatches, started)
		}
		return repairMismatchedConsumer(ctx, root, data, receiver, env, item, state, started, settled, cache)
	case materialsync.StepKeepCopy:
		source, _, err := openPlainRegularConsumer(data, cleanPath, state.fp)
		if err != nil {
			return "", nil, err
		}
		if env.onConsumerHash != nil {
			env.onConsumerHash(cleanPath)
		}
		_, err = receiver.receive(ctx, item.Key, source)
		if closeErr := source.Close(); err == nil {
			err = closeErr
		}
		if errors.Is(err, errMaterialTransferDigestMismatch) {
			afterInfo, statErr := data.Lstat(cleanPath)
			if statErr != nil {
				return "", nil, statErr
			}
			afterFP, hasAfterFP := fileFingerprint(afterInfo)
			if !consumerSettled(afterInfo, afterFP, hasAfterFP, started, settled) {
				return "", nil, errMaterialConsumerWriting
			}
			if cache != nil && afterFP == state.fp {
				cache.Record(cleanPath, item.Key, state.fp, materialsync.ConsumerMismatches, started)
			}
			return repairMismatchedConsumer(ctx, root, data, receiver, env, item, state, started, settled, cache)
		}
		if err != nil {
			return "", nil, err
		}
		if cache != nil {
			if afterInfo, statErr := data.Lstat(cleanPath); statErr == nil && afterInfo.Mode().IsRegular() {
				if afterFP, ok := fileFingerprint(afterInfo); ok && afterFP == state.fp {
					cache.Record(cleanPath, item.Key, state.fp, materialsync.ConsumerMatches, started)
				}
			}
		}
		return canonical, nil, nil
	case materialsync.StepRepair:
		return repairMismatchedConsumer(ctx, root, data, receiver, env, item, state, started, settled, cache)
	case materialsync.StepFetch:
		fetched, err := env.fetch(ctx, item)
		if err != nil {
			return "", nil, err
		}
		canonical = fetched
	}
	if err := installMaterialCopy(ctx, root, receiver.root, item); err != nil {
		return canonical, nil, err
	}
	if cache != nil {
		cache.Invalidate(cleanPath)
	}
	return canonical, nil, nil
}

// installMaterialCopy installs this member's canonical copy of item at its
// consumer path through a stage, checked against the key while it is
// copied, so no reader sees part of the file.
func installMaterialCopy(ctx context.Context, root, replicas string, item materialsync.Item) error {
	info, err := os.Lstat(filepath.Join(replicas, item.Key[:2], item.Key))
	if err != nil {
		return err
	}
	source, err := os.OpenRoot(replicas)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer target.Close()
	if err := ensureMaterialParent(target, materialStageDirectory+"/stage"); err != nil {
		return err
	}
	if err := ensureMaterialParent(target, item.Path); err != nil {
		return err
	}
	return copyReceivedMaterial(ctx, source, target, path.Clean(item.Path), item.Key, info.Size(), true)
}
