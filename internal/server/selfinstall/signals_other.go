//go:build !unix

package selfinstall

import "os/exec"

// holdSignals has nothing to hold where there are no terminal signals.
func holdSignals() func() { return func() {} }

// ownProcessGroup has no process groups to give here.
func ownProcessGroup(*exec.Cmd) {}

// terminateOnCancel keeps exec's default here.
func terminateOnCancel(*exec.Cmd) {}
