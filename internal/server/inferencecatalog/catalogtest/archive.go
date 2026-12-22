// Package catalogtest builds synthetic inference catalog package archives for
// tests. The gzip framing is measured at run time so the fixtures follow the
// toolchain used by the test binary.
package catalogtest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/pkg/catalogasset"
)

// blobSize keeps the stored-block archive just above the package cap while
// leaving room for both tar end blocks before the compressed-size cutoff.
const blobSize = 16_774_144

type countingWriter struct {
	writer io.Writer
	bytes  int64
}

func (writer *countingWriter) Write(data []byte) (int, error) {
	written, err := writer.writer.Write(data)
	writer.bytes += int64(written)
	return written, err
}

func packageTar(t testing.TB) []byte {
	t.Helper()
	var buffer bytes.Buffer
	tw := tar.NewWriter(&buffer)
	header := &tar.Header{
		Name:     "blob.bin",
		Mode:     0o644,
		Size:     blobSize,
		ModTime:  time.Unix(0, 0).UTC(),
		Typeflag: tar.TypeReg,
		Format:   tar.FormatUSTAR,
	}
	if err := tw.WriteHeader(header); err != nil {
		t.Fatal(err)
	}
	var zeros [32 << 10]byte
	for remaining := int64(blobSize); remaining > 0; {
		chunk := int64(len(zeros))
		if chunk > remaining {
			chunk = remaining
		}
		if _, err := tw.Write(zeros[:int(chunk)]); err != nil {
			t.Fatal(err)
		}
		remaining -= chunk
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

// gzipArchive compresses tarBytes with a deterministic gzip header carrying
// extraLen bytes of Extra data.
func gzipArchive(t testing.TB, tarBytes []byte, extraLen int) []byte {
	t.Helper()
	var archive bytes.Buffer
	counted := &countingWriter{writer: &archive}
	gz, err := gzip.NewWriterLevel(counted, gzip.NoCompression)
	if err != nil {
		t.Fatal(err)
	}
	if extraLen > 0 {
		gz.Extra = bytes.Repeat([]byte{'x'}, extraLen)
	}
	gz.Header.ModTime = time.Unix(0, 0).UTC()
	gz.Header.OS = 255
	if _, err := gz.Write(tarBytes); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if int64(archive.Len()) != counted.bytes {
		t.Fatalf("archive has %d bytes, counter saw %d", archive.Len(), counted.bytes)
	}
	return archive.Bytes()
}

// gzipFooterTail measures the final empty DEFLATE block plus the RFC 1952
// footer written by gzip.Writer.Close after all data has been flushed.
func gzipFooterTail(t testing.TB) int64 {
	t.Helper()
	var buffer bytes.Buffer
	counted := &countingWriter{writer: &buffer}
	gz, err := gzip.NewWriterLevel(counted, gzip.NoCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gz.Write([]byte{'x'}); err != nil {
		t.Fatal(err)
	}
	if err := gz.Flush(); err != nil {
		t.Fatal(err)
	}
	beforeClose := counted.bytes
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	tail := counted.bytes - beforeClose
	if tail <= 0 {
		t.Fatalf("gzip finalization wrote %d bytes", tail)
	}
	return tail
}

// assertTarComplete verifies that compressed still decodes the full tar
// stream through both end blocks. A truncated footer is expected and ignored
// because the caller intentionally cuts the stream before finalization.
func assertTarComplete(t testing.TB, compressed []byte, wantTarBytes int) {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatal(err)
	}
	data, readErr := io.ReadAll(gz)
	_ = gz.Close()
	if readErr != nil && !errors.Is(readErr, io.ErrUnexpectedEOF) && !errors.Is(readErr, gzip.ErrChecksum) {
		t.Fatalf("read truncated gzip: %v", readErr)
	}
	if len(data) != wantTarBytes {
		t.Fatalf("decompressed %d bytes, want complete tar of %d bytes", len(data), wantTarBytes)
	}
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		_, err := tr.Next()
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatalf("tar stream is incomplete: %v", err)
		}
	}
}

// OversizedEndingAfterTar builds a valid archive whose compressed size first
// crosses the package cap immediately after both tar end blocks. The caller
// must still read the gzip footer before accepting the archive.
func OversizedEndingAfterTar(t testing.TB) []byte {
	t.Helper()
	tarBytes := packageTar(t)
	zeroArchive := gzipArchive(t, tarBytes, 0)
	tail := gzipFooterTail(t)
	target := catalogasset.MaxPackageBytes + 1 + tail
	extraLen := target - int64(len(zeroArchive)) - 2
	if extraLen < 0 {
		t.Fatalf("gzip framing reaches %d bytes after tar end blocks; cannot place cutoff at %d", int64(len(zeroArchive))-tail, catalogasset.MaxPackageBytes+1)
	}
	if extraLen > 0xffff {
		t.Fatalf("gzip Extra padding needs %d bytes, exceeding the 16-bit extra field", extraLen)
	}
	archive := gzipArchive(t, tarBytes, int(extraLen))
	if int64(len(archive)) != target {
		t.Fatalf("fixture archive is %d bytes, want %d", len(archive), target)
	}
	cutoff := archive[:catalogasset.MaxPackageBytes+1]
	assertTarComplete(t, cutoff, len(tarBytes))
	return archive
}

// TruncatedEndingAfterTar builds an under-limit archive with both tar end
// blocks complete, but without the gzip finalization bytes.
func TruncatedEndingAfterTar(t testing.TB) []byte {
	t.Helper()
	tarBytes := packageTar(t)
	archive := gzipArchive(t, tarBytes, 0)
	tail := gzipFooterTail(t)
	if int64(len(archive))-tail > catalogasset.MaxPackageBytes {
		t.Fatalf("truncated fixture is %d bytes, want <= %d", int64(len(archive))-tail, catalogasset.MaxPackageBytes)
	}
	truncated := archive[:int64(len(archive))-tail]
	assertTarComplete(t, truncated, len(tarBytes))
	return truncated
}
