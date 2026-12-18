//go:build linux && !amd64 && !arm64

package materialdigest

const (
	fadviseSequential = 2
	fadviseWillNeed   = 3
)

// fadvise does nothing where the call's argument layout differs (32-bit
// platforms split the offsets); reads are then only slower on a cold disk.
func fadvise(int, int) {}
