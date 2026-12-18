package benchexec

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
)

// A point's detail reference is the published file name (ADR 0118 decision
// 12). Rows older versions wrote carry the writing member's path, absolute or
// relative to its working directory. Every reader resolves a reference here,
// to a name in its own artifact directory, and nowhere else (ADR 0118
// decision 13, ADR 0095 decision 18).

// DetailArtifactDirName is the last directory of every artifact directory a
// server version wrote a detail reference under.
const DetailArtifactDirName = "benchmark-artifacts"

// DetailReferenceName returns the file name the detail reference ref of point
// seq of run runID names. ref is either a clean plain name, or a clean path
// whose last directory is benchmark-artifacts. The name must be the point's
// own: run-<runID>-point-<seq>.jsonl.gz, or that with -<64 lowercase hex>
// before the extension. Anything else does not resolve and is treated as no
// detail.
func DetailReferenceName(ref string, runID uint, seq int) (string, bool) {
	if ref == "" || filepath.Clean(ref) != ref || strings.ContainsAny(ref, "\\\x00") {
		return "", false
	}
	name := filepath.Base(ref)
	if name != ref && filepath.Base(filepath.Dir(ref)) != DetailArtifactDirName {
		return "", false
	}
	prefix := fmt.Sprintf("run-%d-point-%d", runID, seq)
	body, ok := strings.CutSuffix(name, ".jsonl.gz")
	if !ok {
		return "", false
	}
	rest, ok := strings.CutPrefix(body, prefix)
	if !ok {
		return "", false
	}
	if rest == "" {
		return name, true
	}
	digest, ok := strings.CutPrefix(rest, "-")
	if !ok || len(digest) != sha256.Size*2 || strings.Trim(digest, "0123456789abcdef") != "" {
		return "", false
	}
	return name, true
}

// ResolveDetail returns where, in the artifact directory root of this member,
// the detail reference ref of point seq of run runID is (see
// DetailReferenceName). The file may not be there yet.
func ResolveDetail(root, ref string, runID uint, seq int) (string, bool) {
	name, ok := DetailReferenceName(ref, runID, seq)
	if !ok {
		return "", false
	}
	return filepath.Join(root, name), true
}

// PublishedDetailDigest answers the 64-hex SHA-256 digest carried in a
// published detail file name (IsPublishedDetailName).
func PublishedDetailDigest(name string) (string, bool) {
	if !IsPublishedDetailName(name) {
		return "", false
	}
	body := strings.TrimSuffix(name, ".jsonl.gz")
	return body[strings.LastIndexByte(body, '-')+1:], true
}
