//go:build !linux

package procgroup

import (
	"errors"
	"syscall"
)

// Without Linux's per-thread credentials there is nothing to escalate to: a
// refused signal is reported as it came.
func killAsUID(int, int, syscall.Signal) error {
	return errors.New("signalling as another uid is not supported on this platform")
}

func liveOwners(int) ([]int, bool, error) {
	return nil, false, errors.New("process owners are not readable on this platform")
}
