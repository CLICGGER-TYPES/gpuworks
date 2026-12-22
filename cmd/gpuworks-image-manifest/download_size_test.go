package main

import (
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/imagecatalog/manifest"
)

func TestRevisionChangeRequiresNewDownloadMeasurement(t *testing.T) {
	const matrix = `defaults:
  platforms: [linux/amd64]
download_sizes:
  xre5.0.21.46-vllm0.25.1-r1: {linux/amd64: 18544375312}
items:
  - id: xre5.0.21.46-vllm0.25.1
    revision: REVISION
`
	const measurement = "  xre5.0.21.46-vllm0.25.1-r1: {linux/amd64: 18544375312}\n"
	for _, tc := range []struct {
		revision string
		input    string
		want     int64
	}{{"r1", matrix, 18544375312}, {"r2", strings.Replace(matrix, measurement, "", 1), 0}} {
		data := []byte(strings.Replace(tc.input, "REVISION", tc.revision, 1))
		out, err := generate(data, options{Date: "2026-11-26"})
		if err != nil {
			t.Fatal(err)
		}
		m, err := manifest.Parse(out)
		if err != nil {
			t.Fatal(err)
		}
		if len(m.Series) != 1 || len(m.Series[0].Versions) != 1 {
			t.Fatal("expected one catalog version")
		}
		v := m.Series[0].Versions[0]
		if v.Name != "xre5.0.21.46-vllm0.25.1-"+tc.revision || v.DownloadBytes != tc.want {
			t.Errorf("revision %s: catalog tag %s has %d bytes, want %d", tc.revision, v.Name, v.DownloadBytes, tc.want)
		}
	}
	stale := strings.Replace(matrix, "REVISION", "r2", 1)
	if _, err := generate([]byte(stale), options{Date: "2026-11-26"}); err == nil || !strings.Contains(err.Error(), "xre5.0.21.46-vllm0.25.1-r1") {
		t.Fatalf("expected an error naming the orphaned measurement, got %v", err)
	}
}

func TestDownloadSizesValidationAndMultiPlatformMax(t *testing.T) {
	multi := `defaults:
  platforms: [linux/amd64, linux/arm64]
download_sizes:
  cuda13.0-vllm0.30.0-r4: {linux/amd64: 9000, linux/arm64: 12000}
items:
  - id: cuda13.0-vllm0.30.0
    revision: r4
`
	out, err := generate([]byte(multi), options{Date: "2026-11-26"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Parse(out)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Series[0].Versions[0].DownloadBytes; got != 12000 {
		t.Fatalf("multi-platform download bytes = %d, want max 12000", got)
	}
	for name, bad := range map[string]string{
		"missing platform": strings.Replace(multi, ", linux/arm64: 12000", "", 1),
		"non-positive":     strings.Replace(multi, "12000", "0", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := generate([]byte(bad), options{Date: "2026-11-26"}); err == nil {
				t.Fatalf("%s unexpectedly succeeded", name)
			}
		})
	}
}
