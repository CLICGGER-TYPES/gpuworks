//go:build linux && dqlite

package app

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materialsync"
)

// materialQuarantineDirectory is the top-level directory under the server's
// data directory where completion moves settled, mismatched data-tier consumer
// files before installing verified bytes (ADR 0148 decision 8). Registered in
// memberdata.Registry as KindMemberLocalByDesign.
const materialQuarantineDirectory = "material-quarantine"

const (
	defaultMaterialQuarantineMaxFiles = 32
	defaultMaterialQuarantineMaxBytes = int64(2 << 30)
)

// materialQuarantineLimits bounds quarantined files kept per member. Zero
// fields fall back to defaultMaterialQuarantineMax*.
type materialQuarantineLimits struct {
	maxFiles int
	maxBytes int64
}

func (l materialQuarantineLimits) effective() (int, int64) {
	maxFiles := l.maxFiles
	if maxFiles <= 0 {
		maxFiles = defaultMaterialQuarantineMaxFiles
	}
	maxBytes := l.maxBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaterialQuarantineMaxBytes
	}
	return maxFiles, maxBytes
}

// materialQuarantined records one mismatched data-tier consumer file moved to
// quarantine before verified bytes were installed in its place.
type materialQuarantined struct {
	Class          MaterialClass
	OriginalPath   string
	QuarantinePath string
	Digest         string
}

func validSinglePathSegment(s string) bool {
	return s != "" && s != "." && s != ".." && path.Clean(s) == s && !strings.ContainsAny(s, "/\\\x00")
}

// verifyCanonicalCopyForRepair verifies that this member's canonical copy of
// key is a regular file matching key (and expectedBytes when positive). A
// corrupt canonical copy is removed so the caller falls back to fetching from
// a peer holder.
func verifyCanonicalCopyForRepair(ctx context.Context, replicas, key string, expectedBytes int64) (bool, error) {
	source, err := os.OpenRoot(replicas)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer source.Close()
	rel := key[:2] + "/" + key
	info, err := source.Lstat(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxMaterialReplicaBytes || (expectedBytes > 0 && info.Size() != expectedBytes) {
		_ = source.Remove(rel)
		return false, nil
	}
	f, err := source.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if errors.Is(err, syscall.ELOOP) {
			_ = source.Remove(rel)
			return false, nil
		}
		return false, err
	}
	fInfo, statErr := f.Stat()
	if statErr != nil || !fInfo.Mode().IsRegular() || !os.SameFile(info, fInfo) {
		_ = f.Close()
		if statErr != nil {
			return false, statErr
		}
		return false, nil
	}
	h := sha256.New()
	n, copyErr := io.Copy(h, materialContextReader{ctx, io.LimitReader(f, maxMaterialReplicaBytes+1)})
	closeErr := f.Close()
	if copyErr != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, copyErr
	}
	if closeErr != nil {
		return false, closeErr
	}
	if n != info.Size() || hex.EncodeToString(h.Sum(nil)) != key {
		_ = source.Remove(rel)
		return false, nil
	}
	return true, nil
}

// repairMismatchedConsumer safely repairs a settled, mismatched data-tier
// consumer file: it first ensures verified matching bytes exist in the local
// canonical copy (or fetches them from a holder), re-checks the consumer file
// without following symlinks, moves the mismatched consumer file into the
// bounded quarantine directory, and atomically installs the verified bytes
// (ADR 0148 decision 8). When no verified copy is available anywhere, the
// mismatched consumer file is left untouched.
func repairMismatchedConsumer(
	ctx context.Context,
	root string,
	data *os.Root,
	receiver *materialReceiver,
	env materialCompletionIO,
	item materialsync.Item,
	state materialConsumerState,
	started time.Time,
	settled time.Time,
	cache *materialsync.ConsumerDigestCache,
) (string, *materialQuarantined, error) {
	cleanPath := path.Clean(item.Path)
	canonical := filepath.Join(receiver.root, item.Key[:2], item.Key)

	hasValidCopy, err := verifyCanonicalCopyForRepair(ctx, receiver.root, item.Key, item.Bytes)
	if err != nil {
		return "", nil, err
	}
	if !hasValidCopy {
		if env.fetch == nil {
			return "", nil, fmt.Errorf("this member's file differs from the row that names it: %w", errMaterialConsumerDiffers)
		}
		fetched, fetchErr := env.fetch(ctx, item)
		if fetchErr != nil {
			return "", nil, fmt.Errorf("this member's file differs from the row that names it: %w", errMaterialConsumerDiffers)
		}
		canonical = fetched
		hasValidCopy, err = verifyCanonicalCopyForRepair(ctx, receiver.root, item.Key, item.Bytes)
		if err != nil {
			return "", nil, err
		}
		if !hasValidCopy {
			return "", nil, fmt.Errorf("this member's file differs from the row that names it: %w", errMaterialConsumerDiffers)
		}
	}

	if err := checkMaterialExistingParent(data, cleanPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if installErr := installMaterialCopy(ctx, root, receiver.root, item); installErr != nil {
				return "", nil, installErr
			}
			if cache != nil {
				cache.Invalidate(cleanPath)
			}
			return canonical, nil, nil
		}
		return "", nil, err
	}
	currentInfo, err := data.Lstat(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if installErr := installMaterialCopy(ctx, root, receiver.root, item); installErr != nil {
				return "", nil, installErr
			}
			if cache != nil {
				cache.Invalidate(cleanPath)
			}
			return canonical, nil, nil
		}
		return "", nil, err
	}
	if !currentInfo.Mode().IsRegular() {
		return "", nil, errors.New("the material path is not a regular file")
	}
	currentFP, ok := fileFingerprint(currentInfo)
	if !consumerSettled(currentInfo, currentFP, ok, started, settled) || currentFP != state.fp {
		if cache != nil {
			cache.Invalidate(cleanPath)
		}
		return "", nil, errMaterialConsumerWriting
	}

	quarantineRel, err := quarantineConsumerFile(ctx, data, item.Class, cleanPath, currentInfo, currentFP, started, env.quarantineLimits)
	if err != nil {
		return "", nil, fmt.Errorf("quarantine differing material file: %w", err)
	}
	if cache != nil {
		cache.Invalidate(cleanPath)
	}
	event := &materialQuarantined{
		Class:          item.Class,
		OriginalPath:   cleanPath,
		QuarantinePath: quarantineRel,
		Digest:         item.Key,
	}
	if err := installMaterialCopy(ctx, root, receiver.root, item); err != nil {
		return "", event, err
	}
	return canonical, event, nil
}

// quarantineConsumerFile moves cleanPath (verified to still be the regular
// file expectedInfo/expectedFP under plain directories) into
// material-quarantine/<class>/<timestamp>-<basename>, without following
// symlinks and without clobbering existing quarantined files.
func quarantineConsumerFile(ctx context.Context, data *os.Root, class MaterialClass, cleanPath string, expectedInfo os.FileInfo, expectedFP materialsync.FileFingerprint, now time.Time, limits materialQuarantineLimits) (result string, resultErr error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	className := string(class)
	if !validSinglePathSegment(className) {
		return "", fmt.Errorf("invalid material quarantine class %q", className)
	}
	base := path.Base(cleanPath)
	if !validSinglePathSegment(base) {
		return "", fmt.Errorf("invalid material quarantine filename %q", base)
	}
	if err := checkMaterialExistingParent(data, cleanPath); err != nil {
		return "", err
	}
	parentRoot, err := openPlainMaterialDirectory(data, path.Dir(cleanPath))
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, parentRoot.Close()) }()

	quarantineDir := path.Join(materialQuarantineDirectory, className)
	if err := ensureMaterialParent(data, path.Join(quarantineDir, base)); err != nil {
		return "", err
	}
	quarantineRoot, err := openPlainMaterialDirectory(data, quarantineDir)
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, quarantineRoot.Close()) }()

	candidate, err := pickQuarantineFilename(quarantineRoot, base, now)
	if err != nil {
		return "", err
	}
	quarantineRel := path.Join(quarantineDir, candidate)

	linkErr := data.Link(cleanPath, quarantineRel)
	switch {
	case linkErr == nil:
		qInfo, statErr := quarantineRoot.Lstat(candidate)
		if statErr != nil || !qInfo.Mode().IsRegular() || !os.SameFile(expectedInfo, qInfo) ||
			qInfo.Size() != expectedInfo.Size() || !qInfo.ModTime().Equal(expectedInfo.ModTime()) {
			_ = quarantineRoot.Remove(candidate)
			return "", errors.New("material file changed while moving to quarantine")
		}
		if rmErr := removeMaterialOwnedFile(parentRoot, base, expectedInfo); rmErr != nil {
			_ = quarantineRoot.Remove(candidate)
			return "", rmErr
		}
	case errors.Is(linkErr, syscall.EXDEV):
		if err := copyAndRemoveToQuarantine(ctx, parentRoot, base, quarantineRoot, candidate, expectedInfo, expectedFP); err != nil {
			return "", err
		}
	default:
		return "", linkErr
	}

	if err := errors.Join(syncRootDir(quarantineRoot, "."), syncRootDir(parentRoot, ".")); err != nil {
		return quarantineRel, err
	}
	_ = pruneMaterialQuarantine(data, quarantineRel, limits)
	return quarantineRel, nil
}

func pickQuarantineFilename(quarantineRoot *os.Root, base string, now time.Time) (string, error) {
	stamp := now.UTC().Format("20060102T150405Z")
	candidate := stamp + "-" + base
	if _, err := quarantineRoot.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
		return candidate, nil
	} else if err != nil {
		return "", err
	}
	for range 8 {
		var nonce [4]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return "", err
		}
		candidate = stamp + "-" + hex.EncodeToString(nonce[:]) + "-" + base
		if _, err := quarantineRoot.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", errors.New("could not allocate a unique quarantine filename")
}

func copyAndRemoveToQuarantine(ctx context.Context, parentRoot *os.Root, base string, quarantineRoot *os.Root, candidate string, expectedInfo os.FileInfo, expectedFP materialsync.FileFingerprint) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	src, err := parentRoot.OpenFile(base, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	srcInfo, err := src.Stat()
	if err != nil {
		_ = src.Close()
		return err
	}
	srcFP, hasFP := fileFingerprint(srcInfo)
	if !srcInfo.Mode().IsRegular() || !os.SameFile(expectedInfo, srcInfo) || !hasFP || srcFP != expectedFP {
		_ = src.Close()
		return errors.New("material file changed before cross-device quarantine copy")
	}
	if srcInfo.Size() > maxMaterialReplicaBytes {
		_ = src.Close()
		return errors.New("material file exceeds maximum replica size for quarantine")
	}
	dst, err := quarantineRoot.OpenFile(candidate, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = src.Close()
		return err
	}
	n, copyErr := io.Copy(dst, materialContextReader{ctx, io.LimitReader(src, maxMaterialReplicaBytes+1)})
	afterInfo, afterStatErr := src.Stat()
	syncErr := dst.Sync()
	closeErr := errors.Join(dst.Close(), src.Close())
	var mismatchErr error
	if copyErr == nil {
		afterFP, hasAfterFP := fileFingerprint(afterInfo)
		switch {
		case ctx.Err() != nil:
			mismatchErr = ctx.Err()
		case afterStatErr != nil:
			mismatchErr = afterStatErr
		case n != expectedInfo.Size() || n > maxMaterialReplicaBytes:
			mismatchErr = errors.New("material file size changed during cross-device quarantine copy")
		case !hasAfterFP || afterFP != expectedFP:
			mismatchErr = errors.New("material file changed during cross-device quarantine copy")
		}
	}
	if err := errors.Join(copyErr, mismatchErr, syncErr, closeErr); err != nil {
		_ = quarantineRoot.Remove(candidate)
		return err
	}
	if rmErr := removeMaterialOwnedFile(parentRoot, base, expectedInfo); rmErr != nil {
		_ = quarantineRoot.Remove(candidate)
		return rmErr
	}
	return nil
}

type quarantinedEntry struct {
	classDir string
	base     string
	relPath  string
	size     int64
	ctime    int64
	info     os.FileInfo
}

// pruneMaterialQuarantine evicts the oldest quarantined files across all class
// subdirectories when count or total size exceeds limits, always preserving
// keepRel so the file just quarantined is never deleted immediately.
func pruneMaterialQuarantine(data *os.Root, keepRel string, limits materialQuarantineLimits) error {
	maxFiles, maxBytes := limits.effective()
	qRoot, err := openPlainMaterialDirectory(data, materialQuarantineDirectory)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer qRoot.Close()

	classDirs, err := fsReadDir(qRoot, ".")
	if err != nil {
		return err
	}
	var entries []quarantinedEntry
	var totalBytes int64
	for _, dir := range classDirs {
		if !dir.IsDir() || dir.Type()&os.ModeSymlink != 0 {
			continue
		}
		classRoot, err := openPlainMaterialDirectory(qRoot, dir.Name())
		if err != nil {
			continue
		}
		files, readErr := fsReadDir(classRoot, ".")
		if readErr == nil {
			for _, f := range files {
				if !f.Type().IsRegular() {
					continue
				}
				info, infoErr := classRoot.Lstat(f.Name())
				if infoErr != nil || !info.Mode().IsRegular() {
					continue
				}
				fp, _ := fileFingerprint(info)
				entries = append(entries, quarantinedEntry{
					classDir: dir.Name(),
					base:     f.Name(),
					relPath:  path.Join(materialQuarantineDirectory, dir.Name(), f.Name()),
					size:     info.Size(),
					ctime:    fp.Ctime,
					info:     info,
				})
				totalBytes += info.Size()
			}
		}
		_ = classRoot.Close()
	}

	remaining := len(entries)
	if remaining <= maxFiles && totalBytes <= maxBytes {
		return nil
	}
	slices.SortFunc(entries, func(a, b quarantinedEntry) int {
		return cmp.Or(cmp.Compare(a.ctime, b.ctime), cmp.Compare(a.base, b.base), cmp.Compare(a.relPath, b.relPath))
	})
	for _, e := range entries {
		if remaining <= maxFiles && totalBytes <= maxBytes {
			break
		}
		if e.relPath == keepRel || remaining <= 1 {
			continue
		}
		classRoot, openErr := openPlainMaterialDirectory(qRoot, e.classDir)
		if openErr != nil {
			continue
		}
		rmErr := removeMaterialOwnedFile(classRoot, e.base, e.info)
		_ = classRoot.Close()
		if rmErr == nil || errors.Is(rmErr, os.ErrNotExist) {
			remaining--
			totalBytes -= e.size
		}
	}
	return nil
}
