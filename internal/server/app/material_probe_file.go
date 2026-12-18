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

	"gpuworks.ai/gpuworks/internal/server/materialdigest"
)

// materialProbeVerdict is what the holder's HEAD probe found.
type materialProbeVerdict int

const (
	// materialProbeHeld: the current file has the digest.
	materialProbeHeld materialProbeVerdict = iota
	// materialProbeAbsent: the copy is missing or differs (404).
	materialProbeAbsent
	// materialProbeNoVerdict: nothing was compared (503
	// verification-interrupted): the cached digest is still being taken,
	// the file changed while it was read, or the cache stopped.
	materialProbeNoVerdict
)

// probeHeldMaterial checks this holder's canonical copy of digest. An
// admitted trust-root copy is answered from the receiver's digest cache,
// waiting at most materialReproofInterval for a digest under way: the
// prover asks another peer after that hedge anyway (ADR 0109 decision 10,
// amendment of 2026-12-12). Any other copy, data-tier ones of ADR 0115's
// majority hold among them, is hashed here, in the request's context, as
// without a cache.
func probeHeldMaterial(ctx context.Context, receiver *materialReceiver, digest string) (int64, materialProbeVerdict) {
	if cache := receiver.digests; cache != nil {
		rel := path.Join(filepath.Base(receiver.root), digest[:2], digest)
		result, err := cache.Probe(ctx, rel, 0, materialReproofInterval)
		switch {
		case errors.Is(err, materialdigest.ErrNotAdmitted):
		case err == nil && result.Digest == digest && result.Size > 0:
			return result.Size, materialProbeHeld
		case err == nil:
			return 0, materialProbeAbsent
		case ctx.Err() != nil || materialDigestNoVerdict(err):
			return 0, materialProbeNoVerdict
		default:
			return 0, materialProbeAbsent
		}
	}
	size, err := probeMaterialFile(ctx, filepath.Join(receiver.root, digest[:2], digest), digest)
	if err != nil {
		return 0, materialProbeAbsent
	}
	return size, materialProbeHeld
}

// probeMaterialFile hashes the current inode without returning its bytes over
// the network. A size or digest from a prior receipt is not enough here.
func probeMaterialFile(ctx context.Context, path, digest string) (int64, error) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Size() <= 0 || before.Size() > maxMaterialReplicaBytes {
		return 0, errors.New("material probe source is unavailable")
	}
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return 0, errors.New("material probe source changed before reading")
	}
	hash := sha256.New()
	buffer := make([]byte, 128<<10)
	var count int64
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		n, readErr := file.Read(buffer)
		if n > 0 {
			count += int64(n)
			if count > before.Size() {
				return 0, errors.New("material probe source grew while reading")
			}
			_, _ = hash.Write(buffer[:n])
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return 0, readErr
		}
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(opened, after) || count != before.Size() || hex.EncodeToString(hash.Sum(nil)) != digest {
		return 0, errors.New("material probe source differs")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return count, nil
}
