//go:build unix

package sqliteutil

import (
	"math"
	"math/bits"

	"golang.org/x/sys/unix"
)

func availableDiskBytes(dir string) (uint64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(dir, &stat); err != nil {
		return 0, err
	}
	if stat.Bsize <= 0 {
		return 0, nil
	}
	hi, lo := bits.Mul64(stat.Bavail, uint64(stat.Bsize))
	if hi != 0 {
		return math.MaxUint64, nil
	}
	return lo, nil
}
