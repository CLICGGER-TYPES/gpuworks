package benchexec

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// A point's per-request detail is written to a staging file first and is
// published, under a name carrying its content digest, only as a whole and
// valid gzip stream (ADR 0118, applying ADR 0095 decision 4). A published name
// therefore never gets other bytes: no two control-plane members hold
// different bytes under one material name.

// benchmarkDetailTruncatedMarker is the line a writer appends when it keeps
// only part of a point's records. The reader reports the detail as truncated.
const benchmarkDetailTruncatedMarker = "{\"truncated\":true}\n"

// benchmarkDetailStagingPrefix starts every staging and temporary detail file.
// The dot keeps them out of every reference and material listing.
const benchmarkDetailStagingPrefix = ".run-"

// DetailStagingPath is where point seq of run runID is staged.
func DetailStagingPath(root string, runID uint, seq int) string {
	return filepath.Join(root, fmt.Sprintf("%s%d-point-%d.partial", benchmarkDetailStagingPrefix, runID, seq))
}

// ParseDetailStaging reports the run and point a staging file name
// belongs to. Other names that start like one are a crashed writer's
// temporary files (staged reports false, temporary true).
func ParseDetailStaging(name string) (runID uint, seq int, staged, temporary bool) {
	rest, ok := strings.CutPrefix(name, benchmarkDetailStagingPrefix)
	if !ok {
		return 0, 0, false, false
	}
	body, ok := strings.CutSuffix(rest, ".partial")
	run, point, found := strings.Cut(body, "-point-")
	id, runErr := strconv.ParseUint(run, 10, 64)
	n, pointErr := strconv.Atoi(point)
	if !ok || !found || runErr != nil || pointErr != nil || id == 0 || n <= 0 || DetailStagingPath("", uint(id), n) != name {
		return 0, 0, false, true
	}
	return uint(id), n, true, false
}

// RemoveRunDetailStaging removes the staging files of runID in root.
func RemoveRunDetailStaging(root string, runID uint) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if id, _, staged, _ := ParseDetailStaging(entry.Name()); staged && id == runID && entry.Type().IsRegular() {
			_ = os.Remove(filepath.Join(root, entry.Name()))
		}
	}
}

// DetailValid reports whether path is a whole gzip stream (its
// checksum and length verified) of at most limit decompressed bytes.
func DetailValid(path string, limit int64) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return false
	}
	defer gz.Close()
	n, err := io.Copy(io.Discard, io.LimitReader(gz, limit+1))
	return err == nil && n <= limit
}

// SalvageDetail writes the whole records at the start of the staged
// stream as a new valid gzip stream ending in the truncation marker. It reads
// at most limit decompressed bytes and stops at the first decompression error
// or incomplete line. It returns the temporary file and the records kept, or
// an empty path when no record is usable.
func SalvageDetail(staged string, limit int64) (string, int, error) {
	in, err := os.Open(staged)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", 0, nil
		}
		return "", 0, err
	}
	defer in.Close()
	gz, err := gzip.NewReader(in)
	if err != nil {
		return "", 0, nil // no header: nothing of this stream starts here
	}
	defer gz.Close()
	out, err := os.CreateTemp(filepath.Dir(staged), filepath.Base(staged)+".salvage-*")
	if err != nil {
		return "", 0, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = out.Close()
			_ = os.Remove(out.Name())
		}
	}()
	zw := gzip.NewWriter(out)
	reader := bufio.NewReader(io.LimitReader(gz, limit))
	records := 0
	for {
		line, readErr := reader.ReadBytes('\n')
		if readErr != nil || !json.Valid(line) {
			break // an incomplete or broken last line is not a record
		}
		if string(line) == benchmarkDetailTruncatedMarker {
			break // the writer had already stopped keeping records here
		}
		if _, err := zw.Write(line); err != nil {
			return "", 0, err
		}
		records++
	}
	if records == 0 {
		return "", 0, nil
	}
	if _, err := io.WriteString(zw, benchmarkDetailTruncatedMarker); err != nil {
		return "", 0, err
	}
	if err := zw.Close(); err != nil {
		return "", 0, err
	}
	if err := out.Close(); err != nil {
		return "", 0, err
	}
	keep = true
	return out.Name(), records, nil
}

// PublishDetail publishes the file at staged as the detail of point
// seq of run runID and returns the published path. The point then references
// its base name, never the path (ADR 0118 decision 12). The caller removes staged once it no longer needs it
// (after committing the reference). The name carries the content's
// SHA-256: the bytes are synced, linked to the name without replacing it and
// the directory synced before the caller commits the reference. The same
// bytes already there are kept; other bytes under the name (a broken earlier
// write) are replaced as a whole.
func PublishDetail(root string, runID uint, seq int, staged string) (string, error) {
	f, err := os.OpenFile(staged, os.O_RDWR, 0)
	if err != nil {
		return "", err
	}
	digest := sha256.New()
	_, err = io.Copy(digest, f)
	if err == nil {
		err = f.Chmod(0o600)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	sum := hex.EncodeToString(digest.Sum(nil))
	final := filepath.Join(root, fmt.Sprintf("run-%d-point-%d-%s.jsonl.gz", runID, seq, sum))
	if err := os.Link(staged, final); errors.Is(err, os.ErrExist) {
		if existing, hashErr := fileSHA256(final); hashErr != nil || existing != sum {
			// Replace through a second link, so staged stays the caller's.
			replacement := staged + ".publish"
			_ = os.Remove(replacement) // a crashed earlier replacement
			if err := os.Link(staged, replacement); err != nil {
				return "", err
			}
			if err := os.Rename(replacement, final); err != nil {
				_ = os.Remove(replacement)
				return "", err
			}
		}
	} else if err != nil {
		return "", err
	}
	dir, err := os.Open(root)
	if err != nil {
		return "", err
	}
	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return "", err
	}
	return final, nil
}

// KeepPublishedDetail puts a published detail file into this member's
// canonical material copies and replica index through materials before any
// point row commits its name (ADR 0148 decision 4). The committed reference
// remains the published file name (ADR 0118 decision 12). Nil or
// non-replicated materials is a no-op (single server).
func KeepPublishedDetail(ctx context.Context, materials *memberdata.Materials, publishedPath string) error {
	if materials == nil || !materials.Replicated() {
		return nil
	}
	name := filepath.Base(publishedPath)
	digest, ok := PublishedDetailDigest(name)
	if !ok {
		return fmt.Errorf("published benchmark detail name %q carries no digest", name)
	}
	info, err := os.Lstat(publishedPath)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("published benchmark detail %q is not a regular file", name)
	}
	_, err = materials.Keep(ctx, memberdata.ClassBenchmarkDetail, memberdata.Content{
		Path:   publishedPath,
		SHA256: digest,
		Size:   info.Size(),
		Name:   name,
	})
	return err
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// IsPublishedDetailName reports a name PublishDetail gives:
// run-<id>-point-<seq>-<sha256>.jsonl.gz. Older versions wrote fixed names.
func IsPublishedDetailName(name string) bool {
	body, ok := strings.CutSuffix(name, ".jsonl.gz")
	if !ok {
		return false
	}
	cut := strings.LastIndexByte(body, '-')
	if cut < 0 {
		return false
	}
	digest := body[cut+1:]
	if len(digest) != sha256.Size*2 || strings.Trim(digest, "0123456789abcdef") != "" {
		return false
	}
	var runID uint
	var seq int
	if _, err := fmt.Sscanf(body[:cut], "run-%d-point-%d", &runID, &seq); err != nil {
		return false
	}
	return fmt.Sprintf("run-%d-point-%d", runID, seq) == body[:cut] && runID > 0 && seq > 0
}

// DetachDetailStaging gives a staging file that shares its bytes
// with another name (a publication whose reference was never committed) its
// own copy, so writing to it never changes the published bytes. A missing
// file or one with a single name is left as it is.
func DetachDetailStaging(staged string) error {
	info, err := os.Stat(staged)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if links, known := fileLinkCount(info); !known || links <= 1 {
		return nil
	}
	in, err := os.Open(staged)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(staged), filepath.Base(staged)+".detach-*")
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(out.Name(), staged)
	}
	if err != nil {
		_ = os.Remove(out.Name())
	}
	return err
}
