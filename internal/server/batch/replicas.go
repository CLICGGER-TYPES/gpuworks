package batch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The bytes of batch files travel between the members of a control-plane
// cluster as material of class batch-file (ADR 0120 decision 1), through
// Config.Materials: an upload, and an output or error file a batch ends
// with, is committed only once a majority of the members hold its bytes, and
// a member that does not have a file it needs fetches it from one that does.

// ErrNotHeld is a fetch that found no reachable member holding the bytes.
var ErrNotHeld = memberdata.ErrNotHeld

// NotHeldError is ErrNotHeld with the number of members a fetch tried.
type NotHeldError = memberdata.NotHeldError

// HoldBudget bounds how long an upload or an output file waits for a
// majority of the members to hold it: a second per MiB, at least a minute
// (ADR 0120 decision 1.1).
func HoldBudget(size int64) time.Duration {
	return max(time.Minute, time.Duration(size>>20)*time.Second)
}

// holdOnMajority makes a majority of the members hold the file at path,
// within the budget its size gives. Nothing to do on a single server.
func (s *Service) holdOnMajority(ctx context.Context, digest, path string, size int64) error {
	if !s.cfg.Materials.Replicated() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, HoldBudget(size))
	defer cancel()
	_, err := s.cfg.Materials.Put(ctx, memberdata.ClassBatchFile, memberdata.Content{Path: path, SHA256: digest, Size: size})
	return err
}

// notReplicated is the refusal of an upload whose bytes no majority of the
// members holds: nothing was committed, and sending it again may succeed.
func notReplicated(err error) *Error {
	return &Error{Status: 503, Type: "server_error", Code: messages.ErrorBatchFileNotReplicated,
		Message: "the file could not be copied to a majority of the control-plane members; send it again: " + err.Error()}
}

// fileLost is a read of a file whose bytes no member is known to hold: a
// file written before its digest was recorded, which no member took over.
func fileLost(id string) *Error {
	return &Error{Status: 404, Type: "invalid_request_error", Code: messages.ErrorBatchFileLost,
		Message: "no control-plane member holds the content of the file: " + id, Params: map[string]any{"file_id": id}}
}

// memberUnavailable is a read of a file whose bytes members that do not
// answer now hold, after tried of them were tried: the bytes are not lost,
// and sending it again may succeed.
func memberUnavailable(id string, tried int) *Error {
	return &Error{Status: 503, Type: "server_error", Code: messages.ErrorBatchFileMemberUnavailable,
		Message: fmt.Sprintf("the control-plane members that hold the content of the file do not answer (%d tried); send the request again: %s", tried, id),
		Params:  map[string]any{"file_id": id, "members_tried": tried}}
}

// ensureLocal brings the bytes of f to this server's disk when they are not
// there and another member holds them. It reports false when they are not
// here and cannot be brought: a file no member is known to hold, a single
// server, or a fetch nothing served (memberdata.FetchFailed), with the
// number of members it asked; any other error is returned.
func (s *Service) ensureLocal(ctx context.Context, f File) (here bool, tried int, err error) {
	path, err := s.filePath(f.ID)
	if err != nil {
		return false, 0, err
	}
	if _, err := os.Stat(path); err == nil {
		return true, 0, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, 0, err
	}
	if !s.cfg.Materials.Replicated() || f.SHA256 == "" || f.Bytes <= 0 {
		return false, 0, nil
	}
	if err := os.MkdirAll(s.cfg.Dir, 0o750); err != nil {
		return false, 0, err
	}
	tmp, err := os.CreateTemp(s.cfg.Dir, "fetch-*.tmp")
	if err != nil {
		return false, 0, err
	}
	_ = tmp.Close()
	defer os.Remove(tmp.Name())
	if err := s.cfg.Materials.Fetch(ctx, memberdata.Ref{Class: memberdata.ClassBatchFile, Name: f.SHA256, SHA256: f.SHA256, Size: f.Bytes}, tmp.Name()); err != nil {
		// A fetch nothing served, whatever its holders answered, leaves the
		// file not here (ADR 0148 decision 8).
		if memberdata.FetchFailed(err) {
			return false, memberdata.FetchTried(err), nil
		}
		return false, 0, err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return false, 0, err
	}
	return true, 0, nil
}

// fileDigest is the SHA-256 of the file at path, lowercase hex.
func fileDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// IsFileID reports whether name is the id of a stored file, and so the name
// its bytes are kept under: not a partial result or an unfinished upload.
func IsFileID(name string) bool { return idPattern.MatchString(name) }

const segmentFilePrefix = "seg-"

// SegmentFileName is the consumer file name under batch-files/ for a
// replicated partial-result segment with SHA-256 digest (ADR 0120 decision
// 1.4).
func SegmentFileName(digest string) string { return segmentFilePrefix + digest }

// SegmentFileDigest answers the SHA-256 carried by a replicated segment file
// name (seg-<64 lowercase hex>), false for any other name.
func SegmentFileDigest(name string) (string, bool) {
	digest, ok := strings.CutPrefix(name, segmentFilePrefix)
	if !ok || len(digest) != 64 || strings.ToLower(digest) != digest {
		return "", false
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return "", false
	}
	return digest, true
}

// IsSegmentFile reports whether name is a replicated partial-result segment
// file (seg-<sha256>).
func IsSegmentFile(name string) bool {
	_, ok := SegmentFileDigest(name)
	return ok
}

// LocalFileIDs lists the ids of the files whose bytes are on this server's
// disk, for a member that takes over the files written before their digest
// was recorded (ADR 0120 decision 1, existing rows).
func LocalFileIDs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if e.Type().IsRegular() && idPattern.MatchString(e.Name()) {
			ids = append(ids, e.Name())
		}
	}
	return ids, nil
}

// LocalFileDigest is the SHA-256 and length of the bytes of the file id on
// this server's disk in dir.
func LocalFileDigest(dir, id string) (digest string, size int64, err error) {
	if !idPattern.MatchString(id) {
		return "", 0, ErrNotFound
	}
	path := filepath.Join(dir, id)
	info, err := os.Lstat(path)
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, errors.New("a batch file is not a regular file")
	}
	digest, err = fileDigest(path)
	return digest, info.Size(), err
}
