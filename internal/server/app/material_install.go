//go:build linux && dqlite

package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

const materialStageDirectory = ".material-stages"

// materializeReceivedManifest publishes only shared business bytes. The
// caller must have just verified the manifest against live membership and
// local replicas. A partial installation never changes member readiness;
// repeating this operation accepts identical files and rejects conflicts.
func materializeReceivedManifest(ctx context.Context, receiver *materialReceiver, manifest materialManifest) error {
	return materializeReceivedManifestWithProgress(ctx, receiver, manifest, nil, nil)
}

// dataRoot is the consumer directory the caller already verified. When it is
// set, installation keeps that directory and does not open the path again.
// A nil root opens the consumer path for a caller that holds no directory.
// Progress follows completed, verified work; it never acknowledges a manifest.
// Installing new files changes nothing about this member's admission: a proof
// checks the published manifests, and new bytes cannot make it false.
func materializeReceivedManifestWithProgress(ctx context.Context, receiver *materialReceiver, manifest materialManifest, dataRoot *os.Root, progress func() error) error {
	if receiver == nil || manifest.SourceMemberID == 0 || manifest.SourceMemberID == receiver.memberID {
		return errors.New("material installation requires a verified remote source")
	}
	dataDir := filepath.Dir(receiver.root)
	if filepath.Base(receiver.root) != "material-replicas" {
		return errors.New("material installation requires the managed replica root")
	}
	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	var target *os.Root
	if dataRoot != nil {
		// The verified directory can already have been replaced by path.
		// Opening either root before this check would bind the replacement.
		if err := checkMaterialDataRoot(dataDir, dataRoot); err != nil {
			return err
		}
		target = dataRoot
	}
	source, err := os.OpenRoot(receiver.root)
	if err != nil {
		return err
	}
	defer source.Close()
	if target == nil {
		target, err = os.OpenRoot(dataDir)
		if err != nil {
			return err
		}
		defer target.Close()
	}

	var individual []materialManifestFile
	for _, file := range manifest.Files {
		if !validMaterialConsumerPath(file.Class, file.Path) || !validMaterialDigest(file.SHA256) || file.Bytes <= 0 || file.Bytes > maxMaterialReplicaBytes {
			return errors.New("material installation received an invalid manifest entry")
		}
		// A manifest lists the trust roots only (ADR 0148 decision 2); the
		// data-class files reach this member through the completion.
		if tier, _ := memberdata.TierOf(file.Class); tier != memberdata.TierTrustRoot {
			return fmt.Errorf("material installation received %s, which is not a trust root", file.Class)
		}
		receive, _ := memberdata.ReceiveOf(file.Class)
		switch receive {
		case memberdata.ReceiveCheckOnly, memberdata.ReceiveOwnIdentity:
			// The target's master was checked against the manifest already.
			// Member keys, certificate and listener config belong to this target.
		case memberdata.ReceiveFile:
			individual = append(individual, file)
		default:
			return fmt.Errorf("unknown material class %q", file.Class)
		}
	}
	if err := ensureMaterialParent(target, materialStageDirectory+"/stage"); err != nil {
		return err
	}
	if err := removeOrphanedMaterialStages(ctx, target, materialStageDirectory); err != nil {
		return err
	}
	// Earlier versions installed catalog packages through the manifest and
	// may have left a stage behind; none is made any longer.
	if _, err := target.Lstat("catalog-packages"); err == nil {
		if err := removeOrphanedMaterialPackageStages(ctx, target); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	cleanedParents := make(map[string]bool)
	for _, file := range individual {
		parent := path.Dir(file.Path)
		if !cleanedParents[parent] {
			if err := ensureMaterialParent(target, file.Path); err != nil {
				return err
			}
			if err := removeOrphanedMaterialStages(ctx, target, parent); err != nil {
				return err
			}
			cleanedParents[parent] = true
		}
		installErr := copyReceivedMaterial(ctx, source, target, file.Path, file.SHA256, file.Bytes, true)
		if installErr != nil {
			return fmt.Errorf("install %s material %s: %w", file.Class, file.Path, installErr)
		}
		if progress != nil {
			if err := checkMaterialDataRoot(dataDir, target); err != nil {
				return err
			}
			if err := completedMaterialInstallationStage(ctx, progress); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// The receiver serializes installation under its lock. New individual files
// stage in one known directory, so retry cleanup need not walk consumer trees.
// Legacy stages in an old manifest's absent parent cannot be found safely here.
func removeOrphanedMaterialStages(ctx context.Context, target *os.Root, parent string) error {
	root, err := openPlainMaterialDirectory(target, parent)
	if err != nil {
		return err
	}
	return errors.Join(scanMaterialStages(ctx, root, false), root.Close())
}

func removeOrphanedMaterialPackageStages(ctx context.Context, target *os.Root) error {
	root, err := openPlainMaterialDirectory(target, "catalog-packages")
	if err != nil {
		return err
	}
	return errors.Join(scanMaterialStages(ctx, root, true), root.Close())
}

func openPlainMaterialDirectory(parent *os.Root, name string) (*os.Root, error) {
	before, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("material consumer parent is not a plain directory")
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	after, afterErr := parent.Lstat(name)
	if err != nil || afterErr != nil || !os.SameFile(before, opened) || !os.SameFile(before, after) || after.Mode()&os.ModeSymlink != 0 {
		return nil, errors.Join(errors.New("material consumer parent changed before cleanup"), err, afterErr, root.Close())
	}
	return root, nil
}

// ReadDir batches keep memory bounded even when the managed directory has
// many unrelated entries. Only names this installer generates are removed.
func scanMaterialStages(ctx context.Context, root *os.Root, packages bool) (result error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	removed := false
	defer func() {
		if removed {
			result = errors.Join(result, dir.Sync())
		}
		result = errors.Join(result, dir.Close())
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, readErr := dir.ReadDir(128)
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := entry.Name()
			if packages {
				suffix := strings.TrimPrefix(name, ".material-package-")
				if !entry.IsDir() || suffix == name || len(suffix) == 0 || len(suffix) > 10 || strings.Trim(suffix, "0123456789") != "" {
					continue
				}
				if err := root.RemoveAll(name); err != nil {
					return err
				}
			} else {
				suffix := strings.TrimPrefix(name, ".material-")
				if !entry.Type().IsRegular() || suffix == name || len(suffix) != 32 || strings.Trim(suffix, "0123456789abcdef") != "" {
					continue
				}
				if err := root.Remove(name); err != nil {
					return err
				}
			}
			removed = true
		}
		if readErr == io.EOF {
			return ctx.Err()
		}
		if readErr != nil {
			return readErr
		}
	}
}

func ensureMaterialParent(root *os.Root, name string) error {
	parent := path.Dir(name)
	if parent == "." {
		return nil
	}
	current := "."
	for _, part := range strings.Split(parent, "/") {
		current = path.Join(current, part)
		info, err := root.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			if err := root.Mkdir(current, 0700); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			info, err = root.Lstat(current)
			if err == nil {
				err = syncRootDir(root, path.Dir(current))
			}
		}
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("material destination parent is not a plain directory")
		}
	}
	return nil
}

func verifyRootMaterial(ctx context.Context, root *os.Root, name, digest string, size int64) error {
	return verifyRootMaterialAt(ctx, root, name, filepath.Join(root.Name(), filepath.FromSlash(name)), digest, size)
}

func verifyRootMaterialAt(ctx context.Context, root *os.Root, name, cachePath, digest string, size int64) error {
	started := candidateProofStart(ctx)
	verifiedBytes := int64(0)
	defer func() { candidateProofObserve(ctx, proofLocalHash, started, verifiedBytes) }()
	if result, cached, err := cachedMaterialDigest(ctx, cachePath, size); cached {
		verifiedBytes = result.ReadBytes
		return cachedMaterialVerdict(ctx, result, err, digest, errors.New("installed material conflicts with the manifest"))
	}
	before, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err != nil || !before.Mode().IsRegular() || before.Size() != size {
		return errors.New("installed material conflicts with the manifest")
	}
	file, err := root.Open(name)
	if err != nil {
		return err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return errors.New("installed material changed before reading")
	}
	hash := sha256.New()
	buffer := make([]byte, 128<<10)
	count, err := io.CopyBuffer(hash, materialContextReader{ctx, io.LimitReader(file, size+1)}, buffer)
	if err != nil || count != size || hex.EncodeToString(hash.Sum(nil)) != digest || ctx.Err() != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return errors.New("installed material conflicts with the manifest")
	}
	after, err := root.Lstat(name)
	if err != nil || !os.SameFile(opened, after) {
		return errors.New("installed material changed after reading")
	}
	verifiedBytes = count
	return nil
}

func syncRootDir(root *os.Root, name string) error {
	dir, err := root.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// An interrupted or failed stage supplies no progress and no receipt.
func completedMaterialInstallationStage(ctx context.Context, progress func() error) error {
	if progress == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.Join(progress(), ctx.Err())
}

func checkMaterialDataRoot(dataDir string, root *os.Root) error {
	named, err := os.Lstat(dataDir)
	if err != nil {
		return err
	}
	held, err := root.Stat(".")
	if err != nil {
		return err
	}
	if !named.IsDir() || named.Mode()&os.ModeSymlink != 0 || !os.SameFile(named, held) {
		return errors.New("material consumer data root identity changed")
	}
	return nil
}
