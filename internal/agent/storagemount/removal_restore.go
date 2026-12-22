package storagemount

import (
	"os"
	"path/filepath"
)

// RestoreDetachedDirectory puts a staged directory back only if the live
// name is still free. Both containing directories stay open across rename.
func RestoreDetachedDirectory(root *os.Root, from, to string) error {
	source, err := root.OpenRoot(filepath.Dir(from))
	if err != nil {
		return err
	}
	defer source.Close()
	destination, err := root.OpenRoot(filepath.Dir(to))
	if err != nil {
		return err
	}
	defer destination.Close()
	src, err := source.Open(".")
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := destination.Open(".")
	if err != nil {
		return err
	}
	defer dst.Close()
	return renameRemovalNoReplace(int(src.Fd()), filepath.Base(from), int(dst.Fd()), filepath.Base(to))
}
