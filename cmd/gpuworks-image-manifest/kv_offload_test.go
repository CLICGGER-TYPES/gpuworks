package main

import (
	"os"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/imagecatalog/manifest"
)

// The hardware-backed KV offload declarations reach the catalog from the
// matrix, and no other version declares anything (ADR 0098).
func TestGenerateCarriesKVOffloadDeclarations(t *testing.T) {
	matrix, err := os.ReadFile(matrixPath)
	if err != nil {
		t.Fatal(err)
	}
	out, err := generate(matrix, options{Registry: DefaultRegistry, Date: "2026-12-02"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Parse(out)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]manifest.KVOffload{
		"cann9.3-910b-vllm0.35.0.dev1-r1": {MemoryTier: "supported"},
		"dtk26.04-vllm0.21.0-r4":          {MemoryTier: "unsupported", DiskTier: "unsupported"},
		"dtk26.04-vllm0.18.1-r2":          {MemoryTier: "supported", DiskTier: "unsupported", NeedsHMAOff: true},
		"hggc13.0-vllm0.23.0-r2":          {DiskMinKernel: "5.14"},
		"xre5.0.21.46-vllm0.25.1-r1":      {MemoryTier: "unsupported", DiskTier: "unsupported"},
	}
	for _, series := range m.Series {
		for _, version := range series.Versions {
			expected, declared := want[version.Name]
			switch {
			case declared && (version.KVOffload == nil || *version.KVOffload != expected):
				t.Errorf("%s declares %+v, want %+v", version.Name, version.KVOffload, expected)
			case !declared && version.KVOffload != nil:
				t.Errorf("%s declares %+v, which no run on real hardware backs", version.Name, version.KVOffload)
			}
			delete(want, version.Name)
		}
	}
	if len(want) != 0 {
		t.Errorf("versions not in the catalog: %v", want)
	}
}

func TestGenerateRejectsAnInvalidKVOffloadDeclaration(t *testing.T) {
	matrix := `items:
  - id: cuda13.0-vllm0.34.0
    revision: r1
    backend: cuda
    builder: prebuilt
    registry_sources: []
    artifact: swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner@sha256:7101f82edb338dbb5657d8368b3e9e6b2fc517c2bd5ec278c62531c97bb94c5f
    platforms: [linux/amd64]
    capabilities:
      kv_offload:
        memory_tier: maybe
`
	if _, err := generate([]byte(matrix), options{Registry: DefaultRegistry, Date: "2026-12-02"}); err == nil || !strings.Contains(err.Error(), "memory_tier") {
		t.Fatalf("error = %v", err)
	}
}
