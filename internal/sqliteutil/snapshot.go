package sqliteutil

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	// Registers the pure-Go "sqlite" driver.
	_ "github.com/glebarez/go-sqlite"
)

// DefaultSnapshotReserveBytes is the minimum free space left on the scratch
// filesystem beyond the estimated snapshot size before VACUUM INTO runs.
const DefaultSnapshotReserveBytes int64 = 256 << 20

// ErrInsufficientHeadroom reports that the scratch filesystem lacks enough
// free bytes to hold the compacted snapshot plus the safety reserve.
var ErrInsufficientHeadroom = errors.New("insufficient disk headroom for sqlite snapshot")

// ErrSnapshotTooLarge reports that the compacted snapshot exceeded the
// caller's byte cap.
var ErrSnapshotTooLarge = errors.New("sqlite snapshot exceeds byte limit")

// SnapshotOptions bounds an online SQLite VACUUM INTO snapshot.
type SnapshotOptions struct {
	// ReserveBytes is the minimum free headroom required beyond the estimated
	// snapshot size; non-positive defaults to DefaultSnapshotReserveBytes.
	ReserveBytes int64
	// MaxBytes, when positive, rejects compacted snapshots larger than this.
	MaxBytes int64
	// AvailableBytes overrides free-space detection; nil uses the OS statfs check.
	AvailableBytes func(dir string) (uint64, error)
}

// SnapshotFile produces a WAL-free, compacted online snapshot of srcPath using
// SQLite VACUUM INTO inside a private directory under scratchDir (or srcPath's
// directory when scratchDir is empty). It checks disk headroom before running
// and removes the scratch directory on any error or when cleanup is called.
func SnapshotFile(ctx context.Context, srcPath, scratchDir string, opts SnapshotOptions) (snapPath string, size int64, cleanup func() error, err error) {
	if err := ctx.Err(); err != nil {
		return "", 0, nil, err
	}
	if srcPath == "" || strings.ContainsRune(srcPath, 0) {
		return "", 0, nil, errors.New("invalid sqlite source path")
	}
	srcInfo, err := os.Stat(srcPath)
	if err != nil {
		return "", 0, nil, err
	}
	if !srcInfo.Mode().IsRegular() {
		return "", 0, nil, fmt.Errorf("sqlite source %s is not a regular file", srcPath)
	}
	estSize := srcInfo.Size()
	if walInfo, walErr := os.Stat(srcPath + "-wal"); walErr == nil && walInfo.Mode().IsRegular() {
		estSize += walInfo.Size()
	}
	if scratchDir == "" {
		scratchDir = filepath.Dir(srcPath)
	}
	if strings.ContainsRune(scratchDir, 0) {
		return "", 0, nil, errors.New("invalid sqlite scratch directory")
	}
	reserve := opts.ReserveBytes
	if reserve <= 0 {
		reserve = DefaultSnapshotReserveBytes
	}
	availFn := opts.AvailableBytes
	if availFn == nil {
		availFn = availableDiskBytes
	}
	avail, err := availFn(scratchDir)
	if err != nil {
		return "", 0, nil, fmt.Errorf("check disk headroom for %s: %w", scratchDir, err)
	}
	if !hasSnapshotHeadroom(avail, estSize, reserve) {
		return "", 0, nil, fmt.Errorf("%w: available=%d est=%d reserve=%d", ErrInsufficientHeadroom, avail, estSize, reserve)
	}

	tmpDir, err := os.MkdirTemp(scratchDir, ".sqlite-snap-")
	if err != nil {
		return "", 0, nil, fmt.Errorf("create sqlite snapshot scratch dir: %w", err)
	}
	var cleanOnce sync.Once
	var cleanErr error
	clean := func() error {
		cleanOnce.Do(func() {
			cleanErr = os.RemoveAll(tmpDir)
		})
		return cleanErr
	}
	ok := false
	defer func() {
		if !ok {
			_ = clean()
		}
	}()

	destPath := filepath.Join(tmpDir, "snapshot.db")
	if strings.ContainsRune(destPath, 0) {
		return "", 0, nil, errors.New("invalid sqlite snapshot target path")
	}

	db, err := sql.Open("sqlite", srcPath)
	if err != nil {
		return "", 0, nil, WrapOpenError(srcPath, err)
	}
	db.SetMaxOpenConns(1)
	defer func() { _ = db.Close() }()

	if _, err := db.ExecContext(ctx, `PRAGMA busy_timeout=5000;`); err != nil {
		return "", 0, nil, WrapOpenError(srcPath, err)
	}
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, destPath); err != nil {
		return "", 0, nil, fmt.Errorf("vacuum into snapshot: %w", err)
	}
	if err := db.Close(); err != nil {
		return "", 0, nil, err
	}
	if err := os.Chmod(destPath, 0o600); err != nil {
		return "", 0, nil, err
	}
	snapInfo, err := os.Stat(destPath)
	if err != nil {
		return "", 0, nil, err
	}
	if opts.MaxBytes > 0 && snapInfo.Size() > opts.MaxBytes {
		return "", 0, nil, fmt.Errorf("%w: size=%d max=%d", ErrSnapshotTooLarge, snapInfo.Size(), opts.MaxBytes)
	}
	ok = true
	return destPath, snapInfo.Size(), clean, nil
}

func hasSnapshotHeadroom(avail uint64, estSize, reserve int64) bool {
	if estSize < 0 || reserve < 0 {
		return false
	}
	needEst := uint64(estSize)
	needReserve := uint64(reserve)
	if avail < needReserve {
		return false
	}
	return avail-needReserve >= needEst
}
