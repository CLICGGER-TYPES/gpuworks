//go:build !linux && !darwin

package storagemount

import "os"

func mountFileIdentity(*os.File) (string, error) { return "", ErrUnsupported }

func removalDirectoryIdentity(*os.File) (string, error) { return "", ErrUnsupported }

func renameRemovalNoReplace(int, string, int, string) error { return ErrUnsupported }
