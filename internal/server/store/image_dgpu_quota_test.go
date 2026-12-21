package store

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

func TestOnlyOfficialImagesCanDeclareDGPUQuotaFailures(t *testing.T) {
	st, err := Open("file:store_dgpu_image_catalog_declarations?mode=memory&cache=shared", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for _, source := range []string{"community", "custom"} {
		t.Run(source, func(t *testing.T) {
			ref := "example/" + source + ":1"
			_, err := st.UpsertImage(&Image{ImageRef: ref, Engine: "vllm", Source: source, Enabled: true, DGPUSupported: new(false), MooncakeSupported: new(false), PDIPC: new(false)})
			if err != nil {
				t.Fatal(err)
			}
			row, err := st.ImageByRef(ref)
			if err != nil || row.DGPUSupported != nil || row.MooncakeSupported != nil || row.PDIPC != nil {
				t.Fatalf("non-official image declared a capability restriction: %+v, err=%v", row, err)
			}
		})
	}
}
