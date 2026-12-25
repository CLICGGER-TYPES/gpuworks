package imagecatalog

import (
	"encoding/json"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/manifest"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func kvCatalog(t *testing.T, kv *manifest.KVOffload) []byte {
	t.Helper()
	m := manifest.Manifest{SchemaVersion: manifest.RunnerSchema, CatalogVersion: "kv-1", Series: []manifest.ManifestSeries{{
		Name: "vLLM · DTK", Engine: "vllm", Framework: "dtk", Purpose: "inference",
		Versions: []manifest.ManifestVersion{{ImageRef: "gpuworks/gpuworks-runner:dtk26.04-vllm0.18.1-r2", Arch: "amd64", KVOffload: kv}},
	}}}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// A system row's KV offload declaration (ADR 0098) is the manifest's: an
// import writes it, a later import replaces it, and one that drops it leaves
// the row declaring nothing.
func TestCatalogImportOwnsASystemRowsKVOffloadDeclaration(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "imagecatalog_kv_offload"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	const ref = "gpuworks/gpuworks-runner:dtk26.04-vllm0.18.1-r2"
	read := func() store.Image {
		t.Helper()
		row, err := st.ImageByRef(ref)
		if err != nil {
			t.Fatal(err)
		}
		return *row
	}

	if _, err := ImportManifest(st.ImageCatalogRepo(), kvCatalog(t, &manifest.KVOffload{MemoryTier: "supported", DiskTier: "unsupported", NeedsHMAOff: true, DiskMinKernel: "5.14"})); err != nil {
		t.Fatal(err)
	}
	row := read()
	if row.KVMemoryTier != "supported" || row.KVDiskTier != "unsupported" || !row.KVNeedsHMAOff || row.KVDiskMinKernel != "5.14" {
		t.Fatalf("row = %+v", row)
	}

	if _, err := ImportManifest(st.ImageCatalogRepo(), kvCatalog(t, &manifest.KVOffload{MemoryTier: "unsupported"})); err != nil {
		t.Fatal(err)
	}
	row = read()
	if row.KVMemoryTier != "unsupported" || row.KVDiskTier != "" || row.KVNeedsHMAOff || row.KVDiskMinKernel != "" {
		t.Fatalf("replaced row = %+v", row)
	}

	if _, err := ImportManifest(st.ImageCatalogRepo(), kvCatalog(t, nil)); err != nil {
		t.Fatal(err)
	}
	if row = read(); row.KVMemoryTier != "" {
		t.Fatalf("a dropped declaration survived: %+v", row)
	}
}

// Only the image catalog declares: a community or custom row never carries a
// declaration, whatever its caller puts on the entity.
func TestCommunityImagesDeclareNoKVOffload(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "imagecatalog_kv_offload_community"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	row, err := st.UpsertImage(&store.Image{ImageRef: "example/vllm:1", Engine: "vllm", Source: "community", Enabled: true, KVMemoryTier: "unsupported", KVNeedsHMAOff: true})
	if err != nil {
		t.Fatal(err)
	}
	if row.KVMemoryTier != "" || row.KVNeedsHMAOff {
		t.Fatalf("community row = %+v", row)
	}
}
