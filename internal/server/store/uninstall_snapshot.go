package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// uninstallSnapshot avoids even SQLite's WAL read-mark writes to the installed
// database's shared-memory sidecar. SQLite may recover/update only the private
// copy. Compare both sources again after copying: a changing database is unknown,
// never an empty or stale inventory. No schema or journal settings are changed.

// uninstallSnapshotLimits bound a snapshot. A server that is running writes
// to its database now and then (a heartbeat, a checkpoint, the catalog sync
// of a start). One such write landing between the copy and the second read
// is not a database that cannot be read: the snapshot is taken again, after
// a pause that lets a burst of writes pass, up to attempts times and never
// past the deadline. A database that changes during every attempt is still
// unknown.
type uninstallSnapshotLimits struct {
	// fileBytes is the most the database file, or its WAL, may hold.
	fileBytes int64
	// attempts is how many times the copy is taken while it keeps differing.
	attempts int
	// pause is the wait before the second attempt; it doubles for each one
	// after.
	pause time.Duration
	// timeout bounds the snapshot and the queries after it.
	timeout time.Duration
}

// uninstallLimits are the limits of `gpuworks uninstall`: 256 MiB per file,
// 5 attempts 0.2 s, 0.4 s, 0.8 s and 1.6 s apart (3 s in all), 10 seconds.
func uninstallLimits() uninstallSnapshotLimits {
	return uninstallSnapshotLimits{fileBytes: 256 << 20, attempts: 5, pause: 200 * time.Millisecond, timeout: uninstallReadTimeout}
}

// Why a snapshot was not taken; uninstallSnapshotUnknown turns each into the
// checklist item's code. Any other error is the copy itself failing.
var (
	// errUninstallSnapshotChanging: the database or its WAL differed between
	// the copy and the second read on every attempt.
	errUninstallSnapshotChanging = errors.New("database changed while collecting uninstall inventory")
	// errUninstallSnapshotJournal: a rollback journal lies beside the database.
	errUninstallSnapshotJournal = errors.New("rollback journal prevents a consistent uninstall inventory")
	// errUninstallSnapshotTimeout: the deadline passed before the snapshot
	// was taken.
	errUninstallSnapshotTimeout = errors.New("the snapshot was not finished in the time allowed")
)

// uninstallFileTooLarge is a source file over the size limit: the database
// itself or its WAL, at size bytes when it was measured (as it grew past the
// limit while copied, the bytes read by then).
type uninstallFileTooLarge struct {
	name        string
	wal         bool
	size, limit int64
}

func (e *uninstallFileTooLarge) Error() string {
	return fmt.Sprintf("%s holds %d bytes, over the snapshot limit of %d", e.name, e.size, e.limit)
}

// uninstallSnapshotCopied runs between the copy of the database and WAL and
// the second read that compares them, on every attempt. A test changes the
// database there, the one moment a change must make the attempt fail; nil in
// production.
var uninstallSnapshotCopied func()

func uninstallSnapshot(ctx context.Context, source string, limits uninstallSnapshotLimits) (path string, cleanup func(), err error) {
	pause := limits.pause
	for attempt := 1; ; attempt++ {
		path, cleanup, err = uninstallSnapshotOnce(ctx, source, limits.fileBytes)
		if !errors.Is(err, errUninstallSnapshotChanging) || attempt >= limits.attempts {
			return path, cleanup, uninstallSnapshotDeadline(ctx, err)
		}
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", nil, uninstallSnapshotDeadline(ctx, ctx.Err())
		case <-timer.C:
		}
		pause *= 2
	}
}

// uninstallSnapshotDeadline names the deadline as the reason when it is what
// stopped the snapshot: the copy reports it as a bare context error.
func uninstallSnapshotDeadline(ctx context.Context, err error) error {
	var tooLarge *uninstallFileTooLarge
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) && !errors.As(err, &tooLarge) {
		return fmt.Errorf("%w: %w", errUninstallSnapshotTimeout, err)
	}
	return err
}

func uninstallSnapshotOnce(ctx context.Context, source string, fileBytes int64) (path string, cleanup func(), err error) {
	if err := checkUninstallRollbackJournal(source); err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp("", "gpuworks-uninstall-inventory-")
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	path = filepath.Join(dir, "inventory.db")
	var fingerprints [2]string
	// The database, then its write-ahead log beside it; idx 1 is the log.
	for idx, suffix := range []string{"", "-wal"} {
		fingerprints[idx], err = copyUninstallInventoryFile(ctx, source+suffix, path+suffix, idx == 1, fileBytes)
		if err != nil {
			cleanup()
			return "", nil, err
		}
	}
	if uninstallSnapshotCopied != nil {
		uninstallSnapshotCopied()
	}
	for idx, suffix := range []string{"", "-wal"} {
		current, readErr := copyUninstallInventoryFile(ctx, source+suffix, "", idx == 1, fileBytes)
		if readErr != nil {
			cleanup()
			return "", nil, readErr
		}
		if current != fingerprints[idx] {
			cleanup()
			return "", nil, errUninstallSnapshotChanging
		}
	}
	if err := checkUninstallRollbackJournal(source); err != nil {
		cleanup()
		return "", nil, err
	}
	return path, cleanup, nil
}

// copyUninstallInventoryFile copies source, the database or (wal) its
// write-ahead log, which a database that is not in WAL mode does not have.
func copyUninstallInventoryFile(ctx context.Context, source, destination string, wal bool, fileBytes int64) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	input, err := os.Open(source)
	if errors.Is(err, os.ErrNotExist) && wal {
		return "absent", nil
	}
	if err != nil {
		return "", err
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil {
		return "", err
	}
	tooLarge := &uninstallFileTooLarge{name: filepath.Base(source), wal: wal, limit: fileBytes}
	if info.Size() > fileBytes {
		tooLarge.size = info.Size()
		return "", tooLarge
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("inventory source is not a regular file")
	}
	digest := sha256.New()
	var output *os.File
	var writer io.Writer = digest
	if destination != "" {
		output, err = os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return "", err
		}
		writer = io.MultiWriter(output, digest)
	}
	copyErr := copyUninstallSnapshot(ctx, writer, input, fileBytes)
	if errors.Is(copyErr, errUninstallSnapshotGrew) {
		// The bytes read when it passed the limit: at least that large.
		tooLarge.size = fileBytes + 1
		copyErr = fmt.Errorf("%w: %w", tooLarge, copyErr)
	}
	if output != nil {
		copyErr = errors.Join(copyErr, output.Close())
	}
	if copyErr != nil {
		return "", copyErr
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d:%s", info.Size(), hex.EncodeToString(digest.Sum(nil))), nil
}

// Check cancellation between bounded reads; a growing file cannot exceed the
// snapshot budget even when it grows after the initial stat.
// errUninstallSnapshotGrew: a file grew past the size limit while it was
// copied, after its size was read.
var errUninstallSnapshotGrew = errors.New("the file grew past the snapshot limit while it was copied")

func copyUninstallSnapshot(ctx context.Context, destination io.Writer, source io.Reader, fileBytes int64) error {
	buffer := make([]byte, 32<<10)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		count, readErr := source.Read(buffer)
		total += int64(count)
		if total > fileBytes {
			return errUninstallSnapshotGrew
		}
		if count > 0 {
			written, writeErr := destination.Write(buffer[:count])
			if writeErr != nil {
				return writeErr
			}
			if written != count {
				return io.ErrShortWrite
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

// A rollback-journal transaction can spill uncommitted pages into the main
// database. A copied main file without its hot journal is not a safe snapshot.
func checkUninstallRollbackJournal(source string) error {
	if _, err := os.Lstat(source + "-journal"); !errors.Is(err, os.ErrNotExist) {
		return errUninstallSnapshotJournal
	}
	return nil
}
