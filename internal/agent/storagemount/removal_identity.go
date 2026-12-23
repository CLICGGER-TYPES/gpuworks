package storagemount

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
)

// RemovalIdentity includes the kernel identity of the opened root. The name
// used to open it cannot redirect subsequent operations on that handle.
func RemovalIdentity(root *os.Root, configuration string) (string, error) {
	id, err := openedMountIdentity(root)
	if err != nil {
		return "", err
	}
	return removalIdentity(configuration, id), nil
}

// RemovalDirectoryIdentity binds a witness to the opened directory's
// lifetime, including when its inode is reused on the same filesystem.
func RemovalDirectoryIdentity(root *os.Root, configuration string) (string, error) {
	dir, err := root.Open(".")
	if err != nil {
		return "", err
	}
	defer dir.Close()
	id, err := removalDirectoryIdentity(dir)
	if err != nil {
		return "", err
	}
	return removalIdentity(configuration, id), nil
}

// RemovalTargetIdentity binds a directory to its opened storage root, or
// binds the absence of that directory. Renaming it preserves its identity.
func RemovalTargetIdentity(root *os.Root, path string) (string, error) {
	rootID, err := openedMountIdentity(root)
	if err != nil {
		return "", err
	}
	target, err := root.OpenRoot(path)
	if errors.Is(err, os.ErrNotExist) {
		return removalIdentity(rootID, "absent"), nil
	}
	if err != nil {
		return "", err
	}
	defer target.Close()
	dir, err := target.Open(".")
	if err != nil {
		return "", err
	}
	defer dir.Close()
	id, err := removalDirectoryIdentity(dir)
	if err != nil {
		return "", err
	}
	return removalIdentity(rootID, id), nil
}

func openedMountIdentity(root *os.Root) (string, error) {
	f, err := root.Open(".")
	if err != nil {
		return "", err
	}
	defer f.Close()
	return mountFileIdentity(f)
}

func removalIdentity(configuration, identity string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(configuration+" "+identity)))
}
