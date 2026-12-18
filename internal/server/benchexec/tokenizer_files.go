package benchexec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/benchrun"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// TokenizerFiles keeps the tokenizers a server stores for its benchmarks: the
// ones uploaded to it and the ones it pulled back from a node. Each is named
// by its content (tokenizer-<first 16 hex digits of its SHA-256>.json or
// .tiktoken) and referenced as artifact://<name>, so the reference means the
// same file on every member of a control-plane cluster, whatever their data
// directories (ADR 0120 decision 2).
type TokenizerFiles struct {
	// Dir is the server's benchmark artifact directory, absolute.
	Dir string
	// Keep, when set, puts a tokenizer just stored at path into this member's
	// canonical material copies and replica index through memberdata.Materials,
	// so other members can fetch it at once (ADR 0120 decision 2.3, ADR 0148
	// decision 4). An error means no reference may be returned or committed
	// yet. Nil on a single server.
	Keep func(ctx context.Context, digest, path string, size int64) error
	// Fetch, when set, reads the bytes of the tokenizer named name from a
	// member that holds them, for a member that has not received them yet
	// (ADR 0120 decision 2.3). It may return the bytes of any digest
	// starting with the name's prefix; Path checks them. Nil on a single
	// server.
	Fetch func(ctx context.Context, name string) ([]byte, error)
	// RetryInterval is one full material sync interval on a cluster member.
	// Before failing a server-origin run for a missing managed tokenizer,
	// PathForRun waits up to two intervals, retrying once per interval
	// (ADR 0148 decision 5). Zero skips waiting and fails at once when Fetch
	// does not find the bytes.
	RetryInterval time.Duration
	// Sleep waits for d or ctx cancellation between PathForRun retries; nil
	// uses a real timer.
	Sleep func(ctx context.Context, d time.Duration) error
}

// tokenizerDigestDigits is how many hex digits of the SHA-256 name a stored
// tokenizer.
const tokenizerDigestDigits = 16

// legacyFetchedPrefix named the copies pulled back from a node before upload
// and fetch shared one name; they are content-named the same way. v26.11 and
// v26.12 servers wrote them into the artifact directory, where they stay
// after an upgrade.
//
// compat: until v26.12 tokenizer-fetched-<digest> files older servers stored
const legacyFetchedPrefix = "tokenizer-fetched-"

// TokenizerName is the name a tokenizer with these bytes is stored under,
// ext being ".json" or ".tiktoken".
func TokenizerName(raw []byte, ext string) string {
	sum := sha256.Sum256(raw)
	return "tokenizer-" + hex.EncodeToString(sum[:])[:tokenizerDigestDigits] + ext
}

// TokenizerDigestPrefix answers the SHA-256 prefix a content-named tokenizer
// file name carries: tokenizer-<16 hex>.ext, or the older
// tokenizer-fetched-<16 hex>.ext. A name without one (an upload before
// content naming) answers false.
func TokenizerDigestPrefix(name string) (string, bool) {
	ext := filepath.Ext(name)
	if ext != ".json" && ext != benchrun.TiktokenExtension {
		return "", false
	}
	stem := strings.TrimSuffix(name, ext)
	digits, ok := strings.CutPrefix(stem, legacyFetchedPrefix)
	if !ok {
		digits, ok = strings.CutPrefix(stem, "tokenizer-")
	}
	if !ok || len(digits) != tokenizerDigestDigits || strings.Trim(digits, "0123456789abcdef") != "" {
		return "", false
	}
	return digits, true
}

// Store writes raw, a tokenizer whose stored extension is ext, under its
// content name and answers the name. A file already there with the same
// bytes is left as it is; one with other bytes (a torn earlier write) is
// replaced whole. Writers go through a temporary file and a rename, so no
// reader sees part of a file.
func (f TokenizerFiles) Store(ctx context.Context, raw []byte, ext string) (string, error) {
	name := TokenizerName(raw, ext)
	if err := f.write(name, raw); err != nil {
		return "", err
	}
	if f.Keep != nil {
		sum := sha256.Sum256(raw)
		if err := f.Keep(ctx, hex.EncodeToString(sum[:]), filepath.Join(f.Dir, name), int64(len(raw))); err != nil {
			return name, &KeepError{Err: err}
		}
	}
	return name, nil
}

// KeepError is a Store whose file was written to disk but could not be kept in
// this member's canonical copies and replica index; callers must not return or
// commit its reference until Keep succeeds (ADR 0148 decision 4).
type KeepError struct{ Err error }

func (e *KeepError) Error() string {
	return "record the stored tokenizer for the cluster: " + e.Err.Error()
}
func (e *KeepError) Unwrap() error { return e.Err }

// StoreExisting atomically writes verified fetched tokenizer bytes under their
// content-derived name without triggering Keep.
func (f TokenizerFiles) StoreExisting(name string, raw []byte) error {
	prefix, ok := TokenizerDigestPrefix(name)
	if !ok {
		return fmt.Errorf("tokenizer name %q has no digest prefix", name)
	}
	sum := sha256.Sum256(raw)
	if !strings.HasPrefix(hex.EncodeToString(sum[:]), prefix) {
		return fmt.Errorf("the bytes fetched for %s do not match its name", name)
	}
	return f.write(name, raw)
}

func (f TokenizerFiles) write(name string, raw []byte) error {
	if f.Dir == "" {
		return errors.New("benchmark artifact directory unavailable")
	}
	target := filepath.Join(f.Dir, name)
	if current, err := os.ReadFile(target); err == nil && bytes.Equal(current, raw) {
		return nil
	}
	if err := os.MkdirAll(f.Dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(f.Dir, ".tokenizer-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o640); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), target)
}

// Path answers the file a server run opens for file, a tokenizer file
// reference (benchrun.TokenizerFileRef). A managed reference resolves by name
// in this server's own directory: artifact://<name>, or an absolute path
// in a directory named benchmark-artifacts that an older upload stored with
// its member's data directory (ADR 0120 decision 2.4). When this member
// does not have the file yet, Fetch brings it from a member that does and
// it is stored here before the run opens it. Any other reference is opened
// as written. A file nobody holds is fs.ErrNotExist naming the reference.
func (f TokenizerFiles) Path(ctx context.Context, file string) (string, error) {
	name, managed := benchrun.ManagedTokenizerName(file)
	if !managed {
		return file, nil
	}
	if f.Dir == "" {
		return "", errors.New("benchmark artifact directory unavailable")
	}
	local := filepath.Join(f.Dir, name)
	if info, err := os.Lstat(local); err == nil && info.Mode().IsRegular() {
		return local, nil
	}
	missing := &fs.PathError{Op: "open", Path: file, Err: fs.ErrNotExist}
	prefix, named := TokenizerDigestPrefix(name)
	if f.Fetch == nil || !named {
		return "", missing
	}
	raw, err := f.Fetch(ctx, name)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("%w: %w", missing, err)
	}
	sum := sha256.Sum256(raw)
	if !strings.HasPrefix(hex.EncodeToString(sum[:]), prefix) {
		return "", fmt.Errorf("%w: the bytes fetched for %s do not match its name", missing, name)
	}
	if err := f.write(name, raw); err != nil {
		return "", err
	}
	return local, nil
}

// IsMaterialFetchFailed reports whether err came from a cluster material fetch
// that found no reachable holder (ADR 0148 decisions 5 and 8).
func IsMaterialFetchFailed(err error) bool {
	return memberdata.FetchFailed(err)
}

// PathForRun resolves a server-origin run's tokenizer file before any
// benchmark request is sent (ADR 0148 decision 5). On a cluster member, when a
// managed content-named tokenizer is missing locally and Fetch finds no
// reachable holder, it waits up to two full sync intervals (retrying once per
// interval) and then fails persistently with BENCHMARK_TOKENIZER_UNAVAILABLE
// (params.tokenizer_ref), leaving the run's recorded TokenizerRef untouched.
func (f TokenizerFiles) PathForRun(ctx context.Context, file string) (string, error) {
	path, err := f.Path(ctx, file)
	if err == nil {
		return path, nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	name, managed := benchrun.ManagedTokenizerName(file)
	if !managed || f.Fetch == nil {
		return "", err
	}
	if _, named := TokenizerDigestPrefix(name); !named {
		return "", err
	}
	if !memberdata.FetchFailed(err) {
		return "", err
	}
	if interval := f.RetryInterval; interval > 0 {
		for range 2 {
			if waitErr := f.sleep(ctx, interval); waitErr != nil {
				return "", waitErr
			}
			path, err = f.Path(ctx, file)
			if err == nil {
				return path, nil
			}
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if !memberdata.FetchFailed(err) {
				return "", err
			}
		}
	}
	return "", messages.BenchmarkTokenizerUnavailable(file)
}

func (f TokenizerFiles) sleep(ctx context.Context, d time.Duration) error {
	if f.Sleep != nil {
		return f.Sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
