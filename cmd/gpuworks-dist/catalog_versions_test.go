package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/manifest"
)

func TestPublishedCatalogDatesFollowVisibleChanges(t *testing.T) {
	in := realInput(t, distDir(t, "gpuworks-aaaa-linux-amd64.tar.gz"))
	publish := func(version string, size int, ipc bool, note string) distribution.Index {
		t.Helper()
		in.ImageCatalog = []byte(fmt.Sprintf(`{"schema_version":10,"catalog_version":%q,"series":[{"name":"runners","versions":[{"image_ref":"runner:test","auto_select":"manual","download_size_bytes":%d,"capabilities":{"pd_ipc":%t},"notes":%q}]}]}`, version, size, ipc, note))
		in.OutDir = filepath.Join(t.TempDir(), "tree")
		index, err := assemble(in)
		if err != nil {
			t.Fatal(err)
		}
		in.Previous = filepath.Join(in.OutDir, in.Channel, "index.json")
		if !bytes.Equal(readTree(t, in.OutDir, index.ImageCatalogV10.Path), in.ImageCatalog) {
			t.Fatal("the full catalog must remain the embedded file")
		}
		return index
	}
	projections := func(x distribution.Index) []*distribution.CatalogFile {
		return []*distribution.CatalogFile{x.ImageCatalog, x.ImageCatalogV4, x.ImageCatalogV5, x.ImageCatalogV6, x.ImageCatalogV7, x.ImageCatalogV8, x.ImageCatalogV9}
	}
	firstIndex := publish("2026-12-20.11111111", 100, false, "one")
	first := projections(firstIndex)
	for i, file := range first {
		m, err := manifest.Parse(readTree(t, in.OutDir, file.Path))
		if err != nil || m.SchemaVersion != i+3 || !m.IsLegacyProjection() || m.CatalogVersion != file.Version {
			t.Fatalf("schema %d: unexpected publication %q: %v", i+3, file.Version, err)
		}
		if m.SchemaVersion < manifest.MooncakeSchema {
			if !strings.HasPrefix(file.Version, fmt.Sprintf("schema%d.", i+3)) || len(file.Version) != len("schema3.")+64 {
				t.Fatalf("schema %d lost its full marker: %s", i+3, file.Version)
			}
		} else if !strings.HasPrefix(file.Version, fmt.Sprintf("schema%d.", i+3)) || len(file.Version) != len("schema8.")+8 {
			t.Fatalf("schema %d lost its short marker: %s", i+3, file.Version)
		}
		if file.CatalogDate != "2026-12-20" {
			t.Fatalf("schema %d: missing date in %s", i+3, file.Version)
		}
	}
	correctedIndex := publish("2026-12-21.22222222", 101, false, "one")
	if correctedIndex.ImageCatalogV10.CatalogDate != "2026-12-21" || correctedIndex.TemplateCatalog.CatalogDate != "" {
		t.Fatal("only image entries carry the source date")
	}
	corrected := projections(correctedIndex)
	for i, file := range corrected {
		if *file != *first[i] {
			t.Fatalf("download size changed schema %d file", i+3)
		}
	}
	ipc := publish("2026-12-22.33333333", 101, true, "one")
	if *ipc.ImageCatalogV8 != *firstIndex.ImageCatalogV8 || ipc.ImageCatalogV9.CatalogDate != "2026-12-22" || ipc.ImageCatalogV9.Version == firstIndex.ImageCatalogV9.Version {
		t.Fatal("only schema 9 can see the new IPC capability")
	}
	changed := publish("2026-12-22.44444444", 101, true, "two")
	if changed.ImageCatalogV8.CatalogDate != "2026-12-22" || changed.ImageCatalogV8.Version == ipc.ImageCatalogV8.Version || changed.ImageCatalogV9.Version == ipc.ImageCatalogV9.Version {
		t.Fatal("a visible edit must update the version, even on the same day")
	}
	// A source without a date can still reproduce a previously dated projection.
	repeated := publish("local-build", 102, true, "two")
	again := projections(repeated)
	next := projections(publish("2026-12-24.55555555", 103, true, "two"))
	for i, prior := range projections(changed) {
		if *again[i] != *prior || *next[i] != *prior {
			t.Fatalf("schema %d lost its date across an undated rebuild", i+3)
		}
	}
	if repeated.ImageCatalogV10.CatalogDate != "" {
		t.Fatal("a different full catalog inherited the previous date")
	}
	undated := publish("local-build", 101, true, "three")
	if undated.ImageCatalogV8.CatalogDate != "" || undated.ImageCatalogV10.CatalogDate != "" {
		t.Fatal("do not infer a catalog date from the release or publication time")
	}
}
