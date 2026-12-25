package imagecatalog

import (
	"encoding/json"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/manifest"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestCatalogOwnsDGPUMemoryQuotaDeclaration(t *testing.T) {
	testImageDeclaration(t, "gpuworks/gpuworks-runner:cann9.2-910b-vllm0.32.0rc1-r1", "dgpu")
}

func TestCatalogOwnsMooncakeDeclaration(t *testing.T) {
	testImageDeclaration(t, "gpuworks/gpuworks-runner:dtk26.04-vllm0.18.1-r2", "mooncake")
}

func TestCatalogOwnsPDIPCDeclaration(t *testing.T) {
	testImageDeclaration(t, "swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:hggc13.0-sglang0.5.23-r1", "pd_ipc")
}

func testImageDeclaration(t *testing.T, image, capability string) {
	st, err := store.Open(memdb.DSN(t, "imagecatalog_capability"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mirror := "quay.io/" + strings.TrimPrefix(image, "swr.cn-southwest-2.myhuaweicloud.com/")
	catalog, err := Seed()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ImportManifest(st.ImageCatalogRepo(), SeedJSON()); err != nil {
		t.Fatal(err)
	}
	check := func(ref string, want *bool) {
		t.Helper()
		row, err := st.ResolveImageRef(ref)
		if err != nil {
			t.Fatal(err)
		}
		got := row.DGPUSupported
		switch capability {
		case "mooncake":
			got = row.MooncakeSupported
		case "pd_ipc":
			got = row.PDIPC
		}
		if (got == nil) != (want == nil) || want != nil && *got != *want {
			t.Fatalf("capability declaration for %q: row=%+v, want %v", ref, row, want)
		}
	}
	check(image, new(false))
	check(mirror, new(false))
	check("swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:hggc13.0-vllm0.34.0-r1", nil)

	importCapability := func(version string, support *bool) {
		t.Helper()
		for _, series := range catalog.Series {
			for i := range series.Versions {
				if series.Versions[i].ImageRef == image {
					caps := &series.Versions[i].Capabilities
					switch capability {
					case "mooncake":
						caps.Mooncake = support
					case "pd_ipc":
						caps.PDIPC = support
					case "dgpu":
						caps.DGPU = support
					default:
						t.Fatalf("unknown capability %q", capability)
					}
				}
			}
		}
		catalog.CatalogVersion = version
		catalog.SHA256 = manifest.ComputeSHA256(catalog)
		body, err := json.Marshal(catalog)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ImportManifest(st.ImageCatalogRepo(), body); err != nil {
			t.Fatal(err)
		}
		check(mirror, support)
	}
	importCapability("test-supported", new(true))
	importCapability("test-cleared", nil)
}
