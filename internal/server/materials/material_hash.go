//go:build linux && dqlite

package materials

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
)

func HashMaterialFile(ctx context.Context, path string) (string, error) {
	digest, _, err := hashMaterialFileCounting(ctx, path)
	return digest, err
}

// hashMaterialFileCounting answers the digest of the file at path and the
// length of the bytes it was computed over.
func hashMaterialFileCounting(ctx context.Context, path string) (string, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	return hashMaterialReaderCounting(ctx, file)
}

func HashMaterialReader(ctx context.Context, reader io.Reader) (string, error) {
	digest, _, err := hashMaterialReaderCounting(ctx, reader)
	return digest, err
}

func hashMaterialReaderCounting(ctx context.Context, reader io.Reader) (string, int64, error) {
	hash := sha256.New()
	buffer := make([]byte, 128<<10)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		n, err := reader.Read(buffer)
		if n > 0 {
			_, _ = hash.Write(buffer[:n])
			total += int64(n)
		}
		if errors.Is(err, io.EOF) {
			if err := ctx.Err(); err != nil {
				return "", 0, err
			}
			return hex.EncodeToString(hash.Sum(nil)), total, nil
		}
		if err != nil {
			return "", 0, err
		}
	}
}
