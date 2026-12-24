package inferencecatalog

import (
	"bytes"
	"errors"
	"io/fs"
	"path"
)

var ErrMarketEnvelope = errors.New("signed market files must be previewed and confirmed in the marketplace import")

// Recognize the reserved comment even with whitespace, a BOM, an unknown
// version or a second, misplaced envelope. This is dispatch, never trust.
func HasMarketEnvelope(raw []byte) bool {
	if !bytes.Contains(raw, []byte("flitai-release")) {
		return false
	}
	for len(raw) > 0 {
		line, rest, _ := bytes.Cut(raw, []byte{'\n'})
		line = bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(line), []byte("\ufeff")))
		if len(line) > 0 && line[0] == '#' && bytes.HasPrefix(bytes.TrimSpace(line[1:]), []byte("flitai-release")) {
			return true
		}
		raw = rest
	}
	return false
}

// CheckUnmanagedPackage prevents the offline packer from rewrapping releases.
func CheckUnmanagedPackage(fsys fs.FS) error {
	return fs.WalkDir(fsys, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || (name != "manifest.yaml" && path.Base(name) != "model.yaml") {
			return err
		}
		raw, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		if HasMarketEnvelope(raw) {
			return ErrMarketEnvelope
		}
		return nil
	})
}
