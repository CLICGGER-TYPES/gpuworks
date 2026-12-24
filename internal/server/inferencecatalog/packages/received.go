package packages

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The transport digest and the native package digest are distinct. Never
// reconstruct a signed download by archiving its expanded runtime files.
func (s *Store) receivedPath(sha string) (string, error) {
	name, ok := strings.CutPrefix(sha, "sha256:")
	if s == nil || !ok || !digestPattern.MatchString(name) {
		return "", errors.New("invalid received file digest")
	}
	return filepath.Join(s.root, "received", name), nil
}

func receivedDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// PutReceived publishes a complete, private file without replacing an
// existing object. The caller holds the catalog writer through DB commit.
func (s *Store) PutReceived(sha string, raw []byte) (bool, error) {
	path, err := s.receivedPath(sha)
	if err != nil {
		return false, err
	}
	if len(raw) == 0 || receivedDigest(raw) != sha {
		return false, errors.New("received file digest mismatch")
	}
	dir := filepath.Dir(path)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return false, err
	}
	file, err := os.CreateTemp(dir, ".pending-")
	if err != nil {
		return false, err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(raw); err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return false, err
	}
	err = os.Link(file.Name(), path)
	if errors.Is(err, os.ErrExist) {
		prior, readErr := s.ReadReceived(sha, int64(len(raw)))
		if readErr != nil {
			return false, readErr
		}
		if !bytes.Equal(prior, raw) {
			return false, errors.New("conflicting received file")
		}
		return false, nil
	}
	return err == nil, err
}

// KeepReceived makes a file written by PutReceived available to the other
// members of a cluster. A release may name the file only after it returns. On
// a single server there is nothing to do.
func (s *Store) KeepReceived(ctx context.Context, sha string, size int64) error {
	path, err := s.receivedPath(sha)
	if err != nil {
		return err
	}
	m := s.replicatedMaterials()
	if m == nil {
		return nil
	}
	name := filepath.Base(path)
	_, err = m.Keep(ctx, memberdata.ClassCatalogOriginal, memberdata.Content{Path: path, SHA256: name, Size: size, Name: name})
	return err
}

func (s *Store) replicatedMaterials() *memberdata.Materials {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.materials.Replicated() {
		return s.materials
	}
	return nil
}

// fetchReceived brings the file from another member. A row can name a file
// this member has not copied yet, which is a delay and not a damaged copy.
func (s *Store) fetchReceived(path string) error {
	m := s.replicatedMaterials()
	if m == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultPackageFetchTimeout)
	defer cancel()
	name := filepath.Base(path)
	err := m.Fetch(ctx, memberdata.Ref{Class: memberdata.ClassCatalogOriginal, Name: name, SHA256: name}, path)
	if err != nil && memberdata.FetchFailed(err) {
		return messages.MaterialNotOnThisMember(string(memberdata.ClassCatalogOriginal), name)
	}
	return err
}

// ReadReceived returns the original bytes. A cluster member that lacks them
// asks the others first; when none answers with them the error is the
// retryable messages.MaterialNotOnThisMember.
func (s *Store) ReadReceived(sha string, limit int64) ([]byte, error) {
	path, err := s.receivedPath(sha)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err = s.fetchReceived(path); err != nil {
			return nil, err
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("invalid received file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit || receivedDigest(body) != sha {
		return nil, errors.New("damaged received file")
	}
	return body, nil
}

func (s *Store) RemoveReceived(sha string) error {
	path, err := s.receivedPath(sha)
	if err != nil {
		return err
	}
	return os.Remove(path)
}

// PruneReceived runs at standalone startup before any writers. Keep all
// historical releases, even those no longer selected by a copy.
func (s *Store) PruneReceived(referenced []string) error {
	dir := filepath.Join(s.root, "received")
	items, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, sha := range referenced {
		keep[sha] = true
	}
	for _, item := range items {
		name := item.Name()
		if !item.Type().IsRegular() || keep["sha256:"+name] {
			continue
		}
		if digestPattern.MatchString(name) || strings.HasPrefix(name, ".pending-") {
			if err = os.Remove(filepath.Join(dir, name)); err != nil {
				return err
			}
		}
	}
	return nil
}
