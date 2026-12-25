//go:build !unix

package sqliteutil

import "errors"

func availableDiskBytes(string) (uint64, error) {
	return 0, errors.New("disk headroom check is unsupported on this platform")
}
