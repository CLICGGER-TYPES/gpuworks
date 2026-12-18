//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	// sshHostKeysMaterialPath is the data-directory-relative path of the SSH
	// host-key TOFU file (ADR 0148 decision 1).
	sshHostKeysMaterialPath = "ssh-hostkeys.json"
	// maxSSHHostKeysTOFUBytes bounds reading ssh-hostkeys.json during TOFU
	// verification.
	maxSSHHostKeysTOFUBytes = 16 << 20
)

// errMaterialSSHHostKeysTOFUAppend reports that ssh-hostkeys.json contains
// every previously published host->key binding unchanged plus newly appended
// hosts (ADR 0148 decision 1). It is pending republication, never a negative
// trust-root verdict.
var errMaterialSSHHostKeysTOFUAppend = errors.New("ssh-hostkeys.json has TOFU-appended host keys pending republication")

// errMaterialSSHHostKeysMalformed reports that ssh-hostkeys.json cannot be
// parsed as a valid host->key JSON object. It is a negative trust-root verdict
// and must never be republished.
var errMaterialSSHHostKeysMalformed = errors.New("ssh-hostkeys.json is malformed")

// parseSSHHostKeysObject strictly parses a JSON object mapping non-empty SSH
// endpoint strings to non-empty fingerprint strings, rejecting null, arrays,
// non-string values, duplicate keys, and trailing tokens.
func parseSSHHostKeysObject(raw []byte) (map[string]string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, false
	}
	entries := map[string]string{}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, ok := keyTok.(string)
		if !ok || strings.TrimSpace(key) == "" {
			return nil, false
		}
		if _, dup := entries[key]; dup {
			return nil, false
		}
		valTok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		val, ok := valTok.(string)
		if !ok || strings.TrimSpace(val) == "" {
			return nil, false
		}
		entries[key] = val
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return nil, false
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return entries, true
}

// isSSHHostKeysPureTOFUAppend reports whether currentRaw is a valid pure TOFU
// progression over publishedRaw (ADR 0148 decision 1):
//   - currentRaw must parse as a valid host->key JSON object.
//   - When hasPublished is false (no ssh-hostkeys.json was previously
//     published), any valid host->key JSON object (including empty {}) is
//     accepted as an initial TOFU file.
//   - When hasPublished is true, publishedRaw must also parse as a valid
//     host->key JSON object, every published host->key binding must appear
//     unchanged in currentRaw, and currentRaw must contain strictly more host
//     entries than publishedRaw.
func isSSHHostKeysPureTOFUAppend(publishedRaw, currentRaw []byte, hasPublished bool) bool {
	current, ok := parseSSHHostKeysObject(currentRaw)
	if !ok {
		return false
	}
	if !hasPublished {
		return true
	}
	published, ok := parseSSHHostKeysObject(publishedRaw)
	if !ok {
		return false
	}
	for host, pubKey := range published {
		if curKey, exists := current[host]; !exists || curKey != pubKey {
			return false
		}
	}
	return len(current) > len(published)
}

// readRootRegularBounded reads a regular file under root up to maxBytes,
// optionally verifying its expected SHA-256 digest when expectedDigest != "".
func readRootRegularBounded(root *os.Root, name string, maxBytes int64, expectedDigest string) ([]byte, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxBytes {
		return nil, errors.New("material file is not a bounded regular file")
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) != info.Size() {
		return nil, errors.New("material file changed while reading")
	}
	if expectedDigest != "" {
		sum := sha256.Sum256(raw)
		if hex.EncodeToString(sum[:]) != expectedDigest {
			return nil, errors.New("material file digest changed while reading")
		}
	}
	return raw, nil
}

// judgeSSHHostKeysTOFU evaluates whether the differences between inventory and
// manifest consist solely of a valid pure TOFU append on ssh-hostkeys.json,
// using only the file on disk and the published canonical copy under
// replicaRoot (never process memory, ADR 0148 decision 1).
//
// It returns:
//   - tofuAppend=true when ssh-hostkeys.json is the sole differing file and is
//     a valid pure TOFU progression over its published bytes (or initial file).
//   - malformed=true when ssh-hostkeys.json differs from publication and is
//     present on disk but unparseable as a valid host->key JSON object.
func judgeSSHHostKeysTOFU(dataDir, replicaRoot string, differing map[string]materialScanFacts, manifest materialManifest) (tofuAppend, malformed bool, err error) {
	diff, hasDiff := differing[sshHostKeysMaterialPath]
	if !hasDiff {
		return false, false, nil
	}
	if diff.absent {
		// Previously published ssh-hostkeys.json was deleted: negative verdict.
		return false, false, nil
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return false, false, err
	}
	defer root.Close()
	currentRaw, err := readRootRegularBounded(root, sshHostKeysMaterialPath, maxSSHHostKeysTOFUBytes, diff.digest)
	if err != nil {
		return false, false, nil
	}
	if _, ok := parseSSHHostKeysObject(currentRaw); !ok {
		return false, true, nil
	}
	// Only classify as a pure TOFU progression if no other trust root differs.
	if len(differing) != 1 {
		return false, false, nil
	}
	var publishedFile materialManifestFile
	hasPublished := false
	for _, file := range manifest.Files {
		if file.Path == sshHostKeysMaterialPath {
			publishedFile = file
			hasPublished = true
			break
		}
	}
	if !hasPublished {
		return isSSHHostKeysPureTOFUAppend(nil, currentRaw, false), false, nil
	}
	pubCopyPath := filepath.Join(replicaRoot, publishedFile.SHA256[:2], publishedFile.SHA256)
	publishedRaw, err := readReceivedMaterial(context.Background(), pubCopyPath, publishedFile.SHA256, publishedFile.Bytes)
	if err != nil {
		return false, false, nil
	}
	return isSSHHostKeysPureTOFUAppend(publishedRaw, currentRaw, true), false, nil
}

// isInstalledSSHHostKeysTOFUAppend checks whether an installed ssh-hostkeys.json
// file under target is a valid pure TOFU append over the published manifest
// entry whose canonical copy resides under replicaRoot (ADR 0148 decisions 1
// and 8).
func isInstalledSSHHostKeysTOFUAppend(ctx context.Context, target *os.Root, replicaRoot string, file materialManifestFile) bool {
	if file.Path != sshHostKeysMaterialPath || !validMaterialDigest(file.SHA256) || file.Bytes <= 0 || file.Bytes > maxSSHHostKeysTOFUBytes {
		return false
	}
	pubCopyPath := filepath.Join(replicaRoot, file.SHA256[:2], file.SHA256)
	publishedRaw, err := readReceivedMaterial(ctx, pubCopyPath, file.SHA256, file.Bytes)
	if err != nil {
		return false
	}
	currentRaw, err := readRootRegularBounded(target, sshHostKeysMaterialPath, maxSSHHostKeysTOFUBytes, "")
	if err != nil {
		return false
	}
	return isSSHHostKeysPureTOFUAppend(publishedRaw, currentRaw, true)
}

// sshHostKeysTOFUOrdered compares two published manifest entries for
// ssh-hostkeys.json whose canonical copies live under replicaRoot. When one is
// a pure TOFU append of the other, it returns the superset entry and true.
func sshHostKeysTOFUOrdered(ctx context.Context, replicaRoot string, a, b materialManifestFile) (materialManifestFile, bool) {
	if a.Path != sshHostKeysMaterialPath || b.Path != sshHostKeysMaterialPath {
		return materialManifestFile{}, false
	}
	aRaw, err := readReceivedMaterial(ctx, filepath.Join(replicaRoot, a.SHA256[:2], a.SHA256), a.SHA256, a.Bytes)
	if err != nil {
		return materialManifestFile{}, false
	}
	bRaw, err := readReceivedMaterial(ctx, filepath.Join(replicaRoot, b.SHA256[:2], b.SHA256), b.SHA256, b.Bytes)
	if err != nil {
		return materialManifestFile{}, false
	}
	if isSSHHostKeysPureTOFUAppend(aRaw, bRaw, true) {
		return b, true
	}
	if isSSHHostKeysPureTOFUAppend(bRaw, aRaw, true) {
		return a, true
	}
	return materialManifestFile{}, false
}

type sshHostKeysReplaceKind uint8

const (
	sshHostKeysReplaceConflict sshHostKeysReplaceKind = iota
	sshHostKeysReplaceKeepExisting
	sshHostKeysReplaceUpgrade
)

// classifyReceivedSSHHostKeys compares an incoming ssh-hostkeys.json copy from
// source against the already installed file under target:
//   - sshHostKeysReplaceUpgrade: incoming is a pure TOFU append of existing.
//   - sshHostKeysReplaceKeepExisting: existing is already a pure TOFU append
//     of incoming (do not downgrade).
//   - sshHostKeysReplaceConflict: neither is a pure TOFU append of the other.
func classifyReceivedSSHHostKeys(source, target *os.Root, digest string, size int64) sshHostKeysReplaceKind {
	if !validMaterialDigest(digest) || size <= 0 || size > maxSSHHostKeysTOFUBytes {
		return sshHostKeysReplaceConflict
	}
	existingRaw, err := readRootRegularBounded(target, sshHostKeysMaterialPath, maxSSHHostKeysTOFUBytes, "")
	if err != nil {
		return sshHostKeysReplaceConflict
	}
	incomingRaw, err := readRootRegularBounded(source, digest[:2]+"/"+digest, maxSSHHostKeysTOFUBytes, digest)
	if err != nil || int64(len(incomingRaw)) != size {
		return sshHostKeysReplaceConflict
	}
	if isSSHHostKeysPureTOFUAppend(existingRaw, incomingRaw, true) {
		return sshHostKeysReplaceUpgrade
	}
	if isSSHHostKeysPureTOFUAppend(incomingRaw, existingRaw, true) {
		return sshHostKeysReplaceKeepExisting
	}
	return sshHostKeysReplaceConflict
}
