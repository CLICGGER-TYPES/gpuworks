package manifest

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func TestSizeCorrectionsLeaveOlderChannelFilesIdentical(t *testing.T) {
	raw := func(version string, size int) []byte {
		return []byte(fmt.Sprintf(`{"schema_version":10,"catalog_version":%q,"series":[{"name":"images","versions":[{"image_ref":"runner:test","auto_select":"manual","vllm_omni":false,"capabilities":{"dgpu":false,"mooncake":true,"pd_ipc":false},"size_bytes":9000,"kv_offload":{"memory_tier":"unsupported"},"download_size_bytes":%d}]}]}`, version, size))
	}
	for schema, project := range map[int]func([]byte) ([]byte, error){
		3: LegacyCatalog,
		4: SelectionCatalog,
		5: KVOffloadCatalog,
		6: OmniCatalog,
		7: CapabilitiesCatalog,
		8: MooncakeCatalog,
		9: PDIPCCatalog,
	} {
		for _, pair := range [][2]string{{"2026-12-08.01234567", "2026-12-09.89abcdef"}, {"custom-original", "custom-corrected"}} {
			first, err := project(raw(pair[0], 100))
			if err != nil {
				t.Fatal(err)
			}
			second, err := project(raw(pair[1], 101))
			if err != nil || !bytes.Equal(first, second) {
				t.Fatalf("schema %d: size correction changed the old file: %v", schema, err)
			}
			m, err := Parse(first)
			if err != nil || m.SchemaVersion != schema || !m.IsLegacyProjection() || m.SHA256 == "" {
				t.Fatalf("schema %d projection version %q: %v", schema, m.CatalogVersion, err)
			}
			// Released servers tell schema 3 to 7 projections by the full hash.
			wantDigits := 64
			if schema >= 8 {
				wantDigits = 8
			}
			if _, hash, _ := strings.Cut(m.CatalogVersion, "."); len(hash) != wantDigits {
				t.Fatalf("schema %d projection version %q: want %d hash digits", schema, m.CatalogVersion, wantDigits)
			}
			updated := bytes.Replace(raw(pair[1], 101), []byte(`"auto_select"`), []byte(`"notes":"visible correction","auto_select"`), 1)
			changed, err := project(updated)
			if err != nil {
				t.Fatal(err)
			}
			next, err := Parse(changed)
			if err != nil || next.CatalogVersion == m.CatalogVersion || !strings.HasPrefix(m.CatalogVersion, fmt.Sprintf("schema%d.", schema)) {
				t.Fatalf("schema %d: visible correction %q -> %q: %v", schema, m.CatalogVersion, next.CatalogVersion, err)
			}
			v := m.Series[0].Versions[0]
			if v.DownloadBytes != 0 || v.SizeBytes != 9000 || (v.Capabilities.PDIPC != nil) != (schema >= 9) || (v.Capabilities.Mooncake != nil) != (schema >= 8) || (v.Capabilities.DGPU != nil) != (schema >= 7) || (v.VLLMOmni != nil) != (schema >= 6) || (v.KVOffload != nil) != (schema >= 5) || (v.AutoSelect == "manual") != (schema >= 4) || v.Deprecated != (schema == 3) {
				t.Fatalf("schema %d fields: %+v", schema, v)
			}
			if v.Capabilities.DGPU != nil && *v.Capabilities.DGPU {
				t.Fatal("schema 7 projection lost explicit dGPU incompatibility")
			}
		}
	}
}
