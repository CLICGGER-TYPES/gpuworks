//go:build !linux

package materialdigest

// Members run on Linux only; elsewhere there is no cache and New returns
// ErrUnsupported.
func platformOpener() opener { return nil }
