package app

import (
	"archive/tar"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/sysinfo"
)

// Package vars for hermetic unit testing.
var (
	diagReadDmesg = sysinfo.ReadHardwareDmesg
	diagReadHCCN  = sysinfo.ReadAscendHCCNLinks
)

func writeTarBytes(tw *tar.Writer, name string, body []byte, modTime time.Time) error {
	if err := tw.WriteHeader(&tar.Header{
		Name:    name,
		Mode:    0o600,
		Size:    int64(len(body)),
		ModTime: modTime,
	}); err != nil {
		return err
	}
	_, err := tw.Write(body)
	return err
}
