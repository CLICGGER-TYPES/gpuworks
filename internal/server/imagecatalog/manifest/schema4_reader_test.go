package manifest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// The catalog types a schema 4 server (v26.12.0) was built with, copied as
// they were before schema 5 existed. Installed servers decode a published
// catalog into these and recompute its sha256 from them, so a field they do
// not have is silently dropped and the hash no longer matches. This copy
// must never change: it is what is already deployed.
type schema4Manifest struct {
	SchemaVersion  int             `json:"schema_version"`
	CatalogVersion string          `json:"catalog_version"`
	GeneratedAt    string          `json:"generated_at,omitempty"`
	Version        string          `json:"version,omitempty"`
	PublishedAt    string          `json:"published_at,omitempty"`
	SHA256         string          `json:"sha256,omitempty"`
	Signature      string          `json:"signature,omitempty"`
	Series         []schema4Series `json:"series"`
}

type schema4Series struct {
	Name       string           `json:"name"`
	Engine     string           `json:"engine"`
	Purpose    string           `json:"purpose"`
	Framework  string           `json:"framework"`
	Notes      string           `json:"notes,omitempty"`
	CommonArgs []schema4Arg     `json:"common_args,omitempty"`
	CommonEnv  []schema4Env     `json:"common_env,omitempty"`
	Versions   []schema4Version `json:"versions"`
}

type schema4Arg struct {
	Flag        string `json:"flag"`
	Value       string `json:"value,omitempty"`
	Description string `json:"description,omitempty"`
}

type schema4Env struct {
	Key         string `json:"key"`
	Value       string `json:"value,omitempty"`
	Description string `json:"description,omitempty"`
}

type schema4Version struct {
	Name             string   `json:"name,omitempty"`
	ImageRef         string   `json:"image_ref"`
	EngineVersion    string   `json:"engine_version,omitempty"`
	FrameworkVersion string   `json:"framework_version,omitempty"`
	Variant          string   `json:"-"`
	Arch             string   `json:"arch,omitempty"`
	RegistrySources  []string `json:"registry_sources,omitempty"`
	BlobSHA256       string   `json:"blob_sha256,omitempty"`
	SizeBytes        int64    `json:"size_bytes,omitempty"`
	Blob             string   `json:"blob,omitempty"`
	Deprecated       bool     `json:"deprecated,omitempty"`
	DeprecatedSince  string   `json:"deprecated_since,omitempty"`
	RegistryDigest   string   `json:"registry_digest,omitempty"`
	AutoSelect       string   `json:"auto_select,omitempty"`
	RollingTag       bool     `json:"rolling_tag,omitempty"`
	Notes            string   `json:"notes,omitempty"`
}

// readAsSchema4Server is what an installed schema 4 server does with a
// catalog body: decode it, accept schema 2, 3 or 4, and recompute the sha256
// from what it decoded. It also refuses a field the old types do not know,
// which the server would have dropped without a word.
func readAsSchema4Server(t *testing.T, body []byte) schema4Manifest {
	t.Helper()
	var m schema4Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if m.SchemaVersion != 2 && m.SchemaVersion != 3 && m.SchemaVersion != 4 {
		t.Fatalf("a schema 4 server does not read schema %d", m.SchemaVersion)
	}
	strict := json.NewDecoder(bytes.NewReader(body))
	strict.DisallowUnknownFields()
	if err := strict.Decode(new(schema4Manifest)); err != nil {
		t.Fatalf("carries a field a schema 4 server drops: %v", err)
	}
	want := m.SHA256
	m.SHA256 = ""
	canonical, _ := json.Marshal(m)
	sum := sha256.Sum256(canonical)
	if got := hex.EncodeToString(sum[:]); want == "" || got != strings.TrimPrefix(strings.ToLower(want), "sha256:") {
		t.Fatalf("a schema 4 server computes sha256 %s, the catalog states %q", got, want)
	}
	return m
}

// The channel publishes the current catalog with a schema 4 projection and a
// schema 3 one. Installed servers read those, so both have to parse and
// verify with the types those servers were built with (GWKS-592 review B1).
func TestPublishedProjectionsVerifyOnASchema4Server(t *testing.T) {
	seed, err := os.ReadFile("../catalog-seed.json")
	if err != nil {
		t.Fatal(err)
	}
	current, err := Parse(seed)
	if err != nil || current.SchemaVersion != RunnerSchema {
		t.Fatalf("seed schema %d err %v", current.SchemaVersion, err)
	}

	v4, err := SelectionCatalog(seed)
	if err != nil {
		t.Fatal(err)
	}
	projected := readAsSchema4Server(t, v4)
	view := projected // readAsSchema4Server already cleared the wire checksum.
	view.CatalogVersion = ""
	visible, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	versionHash := sha256.Sum256(visible)
	wantVersion := "schema4." + hex.EncodeToString(versionHash[:])
	if projected.SchemaVersion != 4 || projected.CatalogVersion != wantVersion {
		t.Fatalf("v4 projection = schema %d version %q, want 4 and %q", projected.SchemaVersion, projected.CatalogVersion, wantVersion)
	}
	if strings.Contains(string(v4), "kv_offload") {
		t.Fatal("the schema 4 projection carries kv_offload")
	}
	refs := 0
	for _, series := range projected.Series {
		refs += len(series.Versions)
	}
	if want := countVersions(current); refs != want {
		t.Fatalf("the schema 4 projection has %d versions, the catalog %d", refs, want)
	}

	v3, err := LegacyCatalog(seed)
	if err != nil {
		t.Fatal(err)
	}
	if legacy := readAsSchema4Server(t, v3); legacy.SchemaVersion != 3 {
		t.Fatalf("v3 projection = schema %d", legacy.SchemaVersion)
	}
}

func countVersions(m Manifest) int {
	n := 0
	for _, series := range m.Series {
		n += len(series.Versions)
	}
	return n
}
