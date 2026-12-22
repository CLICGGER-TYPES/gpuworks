//go:build linux && dqlite

package materials

import (
	"fmt"
	"os"
	"strings"
)

// MissingError is an inventory that found required material (a file
// the database names, or the member's own master key and identity) with
// nothing at its path. It names every one, with its data-directory-relative
// path, so whoever repairs the member sees them all at once.
type MissingError struct {
	files []MaterialFile
}

// MaterialsMissingNamed bounds how many missing files an error names; the
// count is always complete.
const MaterialsMissingNamed = 20

func (e *MissingError) Error() string {
	names := make([]string, 0, min(len(e.files), MaterialsMissingNamed))
	for _, file := range e.files[:min(len(e.files), MaterialsMissingNamed)] {
		names = append(names, string(file.Class)+" "+file.Path)
	}
	more := ""
	if len(e.files) > MaterialsMissingNamed {
		more = fmt.Sprintf(" and %d more", len(e.files)-MaterialsMissingNamed)
	}
	return fmt.Sprintf("%d required material files are missing: %s%s", len(e.files), strings.Join(names, ", "), more)
}

// Unwrap keeps a missing file an os.ErrNotExist, as a single one was before
// the scan named them all.
func (e *MissingError) Unwrap() error { return os.ErrNotExist }

// paths lists the missing files' data-directory-relative paths.
func (e *MissingError) paths() []string {
	paths := make([]string, 0, len(e.files))
	for _, file := range e.files {
		paths = append(paths, file.Path)
	}
	return paths
}

// named is the first MaterialsMissingNamed paths, with how many it leaves out.
func (e *MissingError) named() (string, int) {
	paths := e.paths()
	shown := paths[:min(len(paths), MaterialsMissingNamed)]
	return strings.Join(shown, ", "), len(paths) - len(shown)
}
