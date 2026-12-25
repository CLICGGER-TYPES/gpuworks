package materialdigest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"path"
	"strings"
)

// hashAll hashes exactly size bytes, ReadBytes at a time; a file that grows
// or shrinks under the read is ErrChanged.
func hashAll(ctx context.Context, r io.Reader, size int64) (string, int64, error) {
	hash := sha256.New()
	buffer := make([]byte, ReadBytes)
	var count int64
	for {
		if err := ctx.Err(); err != nil {
			return "", count, err
		}
		n, err := r.Read(buffer)
		if n > 0 {
			count += int64(n)
			if count > size {
				return "", count, ErrChanged
			}
			_, _ = hash.Write(buffer[:n])
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", count, err
		}
		if n == 0 {
			return "", count, errors.New("material file read made no progress")
		}
	}
	if count != size {
		return "", count, ErrChanged
	}
	return hex.EncodeToString(hash.Sum(nil)), count, nil
}

// validRel accepts "." and clean relative slash paths without "..".
func validRel(rel string) bool {
	if rel == "." {
		return true
	}
	if rel == "" || strings.HasPrefix(rel, "/") || path.Clean(rel) != rel {
		return false
	}
	for _, part := range strings.Split(rel, "/") {
		if part == ".." || part == "." || part == "" {
			return false
		}
	}
	return true
}

func trustedFilesystem(magic int64) bool {
	switch magic {
	case magicExt4, magicXFS, magicBtrfs, magicTmpfs, magicOverlay:
		return true
	}
	return false
}
