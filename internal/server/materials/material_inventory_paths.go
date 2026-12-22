//go:build linux && dqlite

package materials

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// pendingMaterialReference answers the data-directory-relative path of a
// reference with nothing at all at its path: the replicated database already
// names bytes that no publication has brought to this member yet (ADR 0095).
// Anything present, a dangling link included, is left to the full checks, and
// a reference that escapes its directory is still an error.
func pendingMaterialReference(dataRoot, root, ref string) (string, error) {
	path, err := lexicalMaterialPath(root, ref)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	// A missing component below a linked directory is not a plain absence.
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err == nil && parent != filepath.Dir(path) {
		return "", errors.New("material reference traverses a symbolic link")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	rel, err := filepath.Rel(dataRoot, path)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

func lexicalMaterialPath(root, ref string) (string, error) {
	if ref == "" {
		return "", errors.New("empty material reference")
	}
	path := ref
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	path = filepath.Clean(path)
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("material reference escapes its managed directory")
	}
	return path, nil
}

func containedMaterialPath(root, ref string) (string, error) {
	path, err := lexicalMaterialPath(root, ref)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	if resolved != path {
		return "", errors.New("material reference traverses a symbolic link")
	}
	return path, nil
}
