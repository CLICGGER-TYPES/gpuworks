package manifest

import (
	"strings"
	"testing"
)

func TestLegacyCatalogSelection(t *testing.T) {
	raw := []byte(`{"schema_version":4,"catalog_version":"2026-11-26.0123abcd","series":[{"name":"runner","versions":[
 {"image_ref":"runner:manual","auto_select":"manual","registry_sources":["quay.io/team/runner:manual"]},
 {"image_ref":"runner:partial","arch":"multi","auto_select":"arm64"},
 {"image_ref":"runner:general","arch":"amd64"},
 {"image_ref":"runner:retired","auto_select":"manual","deprecated":true,"deprecated_since":"earlier"}]}]}`)
	body, err := LegacyCatalog(raw)
	if err != nil {
		t.Fatal(err)
	}
	m, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if !m.IsLegacyProjection() || m.SHA256 == "" {
		t.Fatalf("unexpected legacy identity %v %s", m.SchemaVersion, m.CatalogVersion)
	}
	versions := m.Series[0].Versions
	for i, want := range []bool{true, false, false, true} {
		if versions[i].Deprecated != want || versions[i].AutoSelect != "" {
			t.Errorf("%s: deprecated=%t auto_select=%q", versions[i].ImageRef, versions[i].Deprecated, versions[i].AutoSelect)
		}
	}
	if m.CatalogVersion != "2026-11-26.0123abcd-schema3" || versions[0].DeprecatedSince != "2026-11-26.0123abcd" || versions[3].DeprecatedSince != "earlier" {
		t.Fatalf("version %q, deprecated since %q / %q", m.CatalogVersion, versions[0].DeprecatedSince, versions[3].DeprecatedSince)
	}
	if versions[1].Arch != "multi" || len(versions[0].RegistrySources) != 1 || versions[0].RegistrySources[0] != "quay.io/team/runner:manual" {
		t.Fatal("lost multi-platform support or template pull sources")
	}
}

func TestLegacyProjectionMarkers(t *testing.T) {
	old := "schema3." + strings.Repeat("a", 64)
	for _, tc := range []struct {
		schema  int
		version string
		want    bool
	}{
		{3, old, true},
		{3, "2026-11-26.0123abcd-schema3", true},
		{3, "local-release-schema3", false},
		{3, "2026-11-26.0123abcg-schema3", false},
		{3, "2026-11-26.0123abcde-schema3", false},
		{3, "schema3." + strings.Repeat("g", 64), false},
		{3, "2026-11-26.0123abcd", false},
		{4, old, false},
		{4, "release-schema3", false},
	} {
		m := Manifest{SchemaVersion: tc.schema, CatalogVersion: tc.version}
		if got := m.IsLegacyProjection(); got != tc.want {
			t.Errorf("schema %d version %q: got %t, want %t", tc.schema, tc.version, got, tc.want)
		}
	}
}

func TestLegacyCatalogWithCustomVersion(t *testing.T) {
	body, err := LegacyCatalog([]byte(`{"schema_version":4,"catalog_version":"local","series":[{"name":"runner","versions":[{"image_ref":"runner:local"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	m, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if !m.IsLegacyProjection() {
		t.Fatalf("unrecognized generated projection %q", m.CatalogVersion)
	}
}

func TestOmniCatalogDropsOnlyTheDGPUQuotaDeclaration(t *testing.T) {
	raw := []byte(`{"schema_version":7,"catalog_version":"2026-12-03.0123abcd","series":[{"name":"runner","versions":[{"image_ref":"runner:declared","auto_select":"manual","kv_offload":{"memory_tier":"supported"},"vllm_omni":false,"capabilities":{"dgpu":false}}]}]}`)
	projected, err := OmniCatalog(raw)
	if err != nil {
		t.Fatal(err)
	}
	m, err := Parse(projected)
	if err != nil || m.SchemaVersion != OmniSchema || !m.IsLegacyProjection() {
		t.Fatalf("schema 6 projection: %q, %v", m.CatalogVersion, err)
	}
	v := m.Series[0].Versions[0]
	if v.Capabilities.DGPU != nil || v.VLLMOmni == nil || *v.VLLMOmni ||
		v.KVOffload == nil || v.KVOffload.MemoryTier != "supported" || v.AutoSelect != "manual" {
		t.Fatalf("schema 6 version = %+v", v)
	}
	m.Series[0].Versions[0].Capabilities.DGPU = new(false)
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "requires schema 7") {
		t.Fatalf("schema 6 must reject a dGPU declaration: %v", err)
	}
}

// A schema 5 catalog projects to schema 4 by dropping only what schema 4
// does not have; a schema 4 catalog has nothing to project.
func TestSelectionCatalogDropsOnlyTheKVOffloadDeclaration(t *testing.T) {
	raw := []byte(`{"schema_version":5,"catalog_version":"2026-12-02.0123abcd","series":[{"name":"runner","versions":[
 {"image_ref":"runner:declared","auto_select":"manual","registry_digest":"sha256:` + strings.Repeat("a", 64) + `","kv_offload":{"memory_tier":"unsupported"}},
 {"image_ref":"runner:plain","arch":"amd64"}]}]}`)
	body, err := SelectionCatalog(raw)
	if err != nil {
		t.Fatal(err)
	}
	m, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if m.SchemaVersion != 4 || m.CatalogVersion != "2026-12-02.0123abcd-schema4" || !m.IsLegacyProjection() {
		t.Fatalf("projection = schema %d version %q", m.SchemaVersion, m.CatalogVersion)
	}
	declared := m.Series[0].Versions[0]
	if declared.KVOffload != nil || declared.AutoSelect != "manual" || declared.RegistryDigest == "" {
		t.Fatalf("declared version = %+v", declared)
	}

	custom, err := SelectionCatalog([]byte(`{"schema_version":5,"catalog_version":"local","series":[{"name":"runner","versions":[{"image_ref":"runner:local"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if m, err := Parse(custom); err != nil || !strings.HasPrefix(m.CatalogVersion, "schema4.") || !m.IsLegacyProjection() {
		t.Fatalf("custom projection = %+v err %v", m, err)
	}

	schema4 := []byte(`{"schema_version":4,"catalog_version":"2026-11-26.0123abcd","series":[{"name":"runner","versions":[{"image_ref":"runner:old"}]}]}`)
	if body, err := SelectionCatalog(schema4); err != nil || string(body) != string(schema4) {
		t.Fatalf("a schema 4 catalog was rewritten: %s %v", body, err)
	}
}

// A schema 5 catalog's schema 3 projection drops the declaration too.
func TestLegacyCatalogFromSchema5(t *testing.T) {
	body, err := LegacyCatalog([]byte(`{"schema_version":5,"catalog_version":"2026-12-02.0123abcd","series":[{"name":"runner","versions":[{"image_ref":"runner:declared","kv_offload":{"disk_min_kernel":"5.14"}}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	m, err := Parse(body)
	if err != nil || m.SchemaVersion != 3 || m.CatalogVersion != "2026-12-02.0123abcd-schema3" || m.Series[0].Versions[0].KVOffload != nil {
		t.Fatalf("projection = %+v err %v", m, err)
	}
}

func TestProjectionMarkers(t *testing.T) {
	for _, tc := range []struct {
		schema  int
		version string
		want    bool
	}{
		{4, "2026-12-02.0123abcd-schema4", true},
		{4, "schema4." + strings.Repeat("b", 64), true},
		{4, "2026-12-02.0123abcd", false},
		{4, "local-schema4", false},
		{5, "2026-12-02.0123abcd-schema4", false},
		{3, "2026-12-02.0123abcd-schema4", false},
		{4, "schema4.0123abcd", false},
		{7, "schema7.0123abcd", false},
		{8, "schema8.0123abcd", true},
		{9, "schema9.0123abcd", true},
		{8, "schema8." + strings.Repeat("b", 64), true},
		{8, "schema8.0123abcg", false},
		{8, "schema8.0123abc", false},
		{8, "schema9.0123abcd", false},
		{10, "schema10.0123abcd", false},
	} {
		m := Manifest{SchemaVersion: tc.schema, CatalogVersion: tc.version}
		if got := m.IsLegacyProjection(); got != tc.want {
			t.Errorf("schema %d version %q: got %t, want %t", tc.schema, tc.version, got, tc.want)
		}
	}
}

func TestOmniDeclarationRequiresSchema6(t *testing.T) {
	for _, value := range []*bool{new(true), new(false)} {
		m := kvManifest(nil)
		m.Series[0].Versions[0].VLLMOmni = value
		for _, schema := range []int{3, 4, 5} {
			m.SchemaVersion = schema
			if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "vllm_omni requires schema 6") {
				t.Fatalf("schema %d accepted Omni declaration: %v", schema, err)
			}
		}
	}
}

func TestSchemaSevenDropsOnlyMooncake(t *testing.T) {
	raw := []byte(`{"schema_version":8,"catalog_version":"2026-12-14.0123abcd","series":[{"name":"runner","versions":[{"image_ref":"runner:declared","auto_select":"manual","capabilities":{"dgpu":false,"mooncake":false}}]}]}`)
	projected, err := CapabilitiesCatalog(raw)
	if err != nil {
		t.Fatal(err)
	}
	m, err := Parse(projected)
	if err != nil || m.SchemaVersion != CapabilitiesSchema || !m.IsLegacyProjection() {
		t.Fatalf("schema 7 projection: %v", err)
	}
	caps := &m.Series[0].Versions[0].Capabilities
	if caps.Mooncake != nil || caps.DGPU == nil || *caps.DGPU {
		t.Fatalf("projected capabilities: %+v", caps)
	}
	caps.Mooncake = new(false)
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "requires schema 8") {
		t.Fatalf("schema 7 accepted mooncake: %v", err)
	}
}

func TestPPUIPCProjectionPreservesOlderCapabilities(t *testing.T) {
	raw := []byte(`{"schema_version":9,"catalog_version":"2026-12-16.0123abcd","series":[{"name":"runner","versions":[{"image_ref":"runner:declared","capabilities":{"dgpu":false,"mooncake":true,"pd_ipc":false}}]}]}`)
	for _, version := range []int{MooncakeSchema, CapabilitiesSchema} {
		body, err := projectCatalog(raw, version)
		if err != nil {
			t.Fatal(err)
		}
		m, err := Parse(body)
		if err != nil || !m.IsLegacyProjection() || m.SchemaVersion != version {
			t.Fatalf("schema %d projection: %v", version, err)
		}
		caps := m.Series[0].Versions[0].Capabilities
		if caps.PDIPC != nil || caps.DGPU == nil || *caps.DGPU ||
			(version == MooncakeSchema && (caps.Mooncake == nil || !*caps.Mooncake)) ||
			(version == CapabilitiesSchema && caps.Mooncake != nil) {
			t.Fatalf("schema %d capabilities: %+v", version, caps)
		}
	}
	if _, err := Parse([]byte(strings.Replace(string(raw), `"schema_version":9`, `"schema_version":8`, 1))); err == nil {
		t.Fatal("schema 8 accepted PPU IPC")
	}
}
