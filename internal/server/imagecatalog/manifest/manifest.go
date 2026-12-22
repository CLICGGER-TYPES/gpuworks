// Package manifest contains the system image catalog schema and importer. It
// deliberately has no persistence or HTTP dependencies so the embedded seed,
// "check for updates", and an uploaded manifest all exercise the same
// validation and upsert semantics.
package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gpuworks.ai/gpuworks/internal/engines"
)

const (
	// SelectionSchema carries automatic selection constraints and registry
	// manifest digests. Servers up to v26.12.0 read it and nothing newer.
	SelectionSchema = 4
	// KVOffloadSchema adds each version's KV offload declaration (ADR 0098).
	KVOffloadSchema = 5
	// OmniSchema carries the optional vLLM-Omni declaration on each image version.
	OmniSchema = 6
	// CapabilitiesSchema adds per-image capabilities, starting with dGPU.
	CapabilitiesSchema = 7
	// MooncakeSchema carries the image's Mooncake transfer engine declaration.
	MooncakeSchema = 8
	// PDIPCSchema carries the optional same-host PD IPC declaration.
	PDIPCSchema = 9
	// DownloadSizeSchema adds per-release compressed registry download bytes.
	DownloadSizeSchema = 10
	// RunnerSchema is the schema the runner catalog generator writes.
	RunnerSchema = DownloadSizeSchema
)

type Manifest struct {
	SchemaVersion  int              `json:"schema_version"`
	CatalogVersion string           `json:"catalog_version"`
	GeneratedAt    string           `json:"generated_at,omitempty"`
	Version        string           `json:"version,omitempty"`
	PublishedAt    string           `json:"published_at,omitempty"`
	SHA256         string           `json:"sha256,omitempty"`
	Signature      string           `json:"signature,omitempty"`
	Series         []ManifestSeries `json:"series"`
}

//nolint:revive // Keep the exported manifest schema name stable for callers.
type ManifestSeries struct {
	Name       string            `json:"name"`
	Engine     string            `json:"engine"`
	Purpose    string            `json:"purpose"`
	Framework  string            `json:"framework"`
	Notes      string            `json:"notes,omitempty"`
	CommonArgs []CommonArg       `json:"common_args,omitempty"`
	CommonEnv  []CommonEnv       `json:"common_env,omitempty"`
	Versions   []ManifestVersion `json:"versions"`
}

//nolint:revive // Keep the exported manifest schema name stable for callers.
type ManifestVersion struct {
	// Name is the version's display name; when empty the series name is used.
	Name             string   `json:"name,omitempty"`
	ImageRef         string   `json:"image_ref"`
	EngineVersion    string   `json:"engine_version,omitempty"`
	FrameworkVersion string   `json:"framework_version,omitempty"`
	Variant          string   `json:"-"` // legacy compatibility; image names carry any variant identity
	Arch             string   `json:"arch,omitempty"`
	RegistrySources  []string `json:"registry_sources,omitempty"`
	BlobSHA256       string   `json:"blob_sha256,omitempty"`
	SizeBytes        int64    `json:"size_bytes,omitempty"`
	DownloadBytes    int64    `json:"download_size_bytes,omitempty"`
	// BlobSHA256, SizeBytes and Blob are written by older catalogs (the
	// retired offline package). They are still parsed so such a manifest's
	// sha256 verifies; the generator no longer produces them.
	Blob            string `json:"blob,omitempty"`
	Deprecated      bool   `json:"deprecated,omitempty"`
	DeprecatedSince string `json:"deprecated_since,omitempty"`
	RegistryDigest  string `json:"registry_digest,omitempty"`
	AutoSelect      string `json:"auto_select,omitempty"`
	RollingTag      bool   `json:"rolling_tag,omitempty"`
	Notes           string `json:"notes,omitempty"`
	// KVOffload is what the version's engine build declares about the
	// engine's native KV offload (ADR 0098); nil declares nothing.
	KVOffload *KVOffload `json:"kv_offload,omitempty"`

	VLLMOmni     *bool             `json:"vllm_omni,omitempty"` // nil means the catalog has no evidence for this version.
	Capabilities ImageCapabilities `json:"capabilities,omitzero"`
}

// ImageCapabilities declares optional capabilities of one image version.
type ImageCapabilities struct {
	// DGPU is nil when admission should rely on the node's capabilities.
	DGPU     *bool `json:"dgpu,omitempty" yaml:"dgpu,omitempty"`
	Mooncake *bool `json:"mooncake,omitempty" yaml:"mooncake,omitempty"`
	PDIPC    *bool `json:"pd_ipc,omitempty" yaml:"pd_ipc,omitempty"`
}

// KVOffload is one image version's KV offload declaration (ADR 0098). Each
// fact is optional; an empty one is not declared.
type KVOffload struct {
	// MemoryTier and DiskTier are engines.KVTierSupport values.
	MemoryTier string `json:"memory_tier,omitempty"`
	DiskTier   string `json:"disk_tier,omitempty"`
	// NeedsHMAOff: a native tier runs only with the hybrid KV cache manager off.
	NeedsHMAOff bool `json:"needs_hma_off,omitempty"`
	// DiskMinKernel is the lowest "major.minor" kernel the disk tier runs on.
	DiskMinKernel string `json:"disk_min_kernel,omitempty"`
}

// Validate holds a declaration to the closed vocabulary.
func (k KVOffload) Validate() error {
	if k == (KVOffload{}) {
		return errors.New("kv_offload declares nothing; leave it out")
	}
	for field, value := range map[string]string{"memory_tier": k.MemoryTier, "disk_tier": k.DiskTier} {
		if !engines.KVTierSupport(value).Valid() {
			return fmt.Errorf("kv_offload.%s %q is not supported or unsupported", field, value)
		}
	}
	if k.DiskMinKernel != "" && !engines.ValidKernelFloor(k.DiskMinKernel) {
		return fmt.Errorf("kv_offload.disk_min_kernel %q is not a major.minor release", k.DiskMinKernel)
	}
	return nil
}

type CommonArg struct {
	Flag        string `json:"flag"`
	Value       string `json:"value,omitempty"`
	Description string `json:"description,omitempty"`
}
type CommonEnv struct {
	Key         string `json:"key"`
	Value       string `json:"value,omitempty"`
	Description string `json:"description,omitempty"`
}

func (m Manifest) Validate() error {
	if m.SchemaVersion < 2 || m.SchemaVersion > RunnerSchema {
		return fmt.Errorf("unsupported manifest schema_version %d", m.SchemaVersion)
	}
	if strings.TrimSpace(m.CatalogVersion) == "" {
		return errors.New("catalog_version is required")
	}
	if len(m.Series) == 0 {
		return errors.New("series is required")
	}
	seen := map[string]bool{}
	for _, s := range m.Series {
		if strings.TrimSpace(s.Name) == "" {
			return errors.New("series name is required")
		}
		if len(s.Versions) == 0 {
			return fmt.Errorf("series %q must contain at least one version", s.Name)
		}
		for _, v := range s.Versions {
			if m.SchemaVersion < SelectionSchema && (v.AutoSelect != "" || v.RegistryDigest != "") {
				return fmt.Errorf("%s: selection policy and registry digest require schema %d", v.ImageRef, SelectionSchema)
			}
			if v.DownloadBytes < 0 {
				return fmt.Errorf("%s: download_size_bytes must be non-negative", v.ImageRef)
			}
			if v.DownloadBytes != 0 && m.SchemaVersion < DownloadSizeSchema {
				return fmt.Errorf("%s: download_size_bytes requires schema %d", v.ImageRef, DownloadSizeSchema)
			}
			if v.Capabilities.PDIPC != nil && m.SchemaVersion < PDIPCSchema {
				return fmt.Errorf("%s: capabilities.pd_ipc requires schema %d", v.ImageRef, PDIPCSchema)
			}
			if v.Capabilities.Mooncake != nil && m.SchemaVersion < MooncakeSchema {
				return fmt.Errorf("%s: capabilities.mooncake requires schema %d", v.ImageRef, MooncakeSchema)
			}
			if v.Capabilities.DGPU != nil && m.SchemaVersion < CapabilitiesSchema {
				return fmt.Errorf("%s: capabilities.dgpu requires schema %d", v.ImageRef, CapabilitiesSchema)
			}
			if v.VLLMOmni != nil && m.SchemaVersion < OmniSchema {
				return fmt.Errorf("%s: vllm_omni requires schema %d", v.ImageRef, OmniSchema)
			}
			if v.KVOffload != nil {
				if m.SchemaVersion < KVOffloadSchema {
					return fmt.Errorf("%s: kv_offload requires schema %d", v.ImageRef, KVOffloadSchema)
				}
				if err := v.KVOffload.Validate(); err != nil {
					return fmt.Errorf("%s: %w", v.ImageRef, err)
				}
			}
			switch v.AutoSelect {
			case "", "manual":
			case "amd64", "arm64":
				if v.Arch != "multi" {
					return fmt.Errorf("%s: partial selection requires a multi-architecture image", v.ImageRef)
				}
			default:
				return fmt.Errorf("%s: unknown auto_select %q", v.ImageRef, v.AutoSelect)
			}
			if v.RegistryDigest != "" {
				hexDigest, ok := strings.CutPrefix(v.RegistryDigest, "sha256:")
				if _, err := hex.DecodeString(hexDigest); !ok || len(hexDigest) != 64 || err != nil {
					return fmt.Errorf("%s: invalid registry digest", v.ImageRef)
				}
			}
			if err := ValidateTagged(v.ImageRef); err != nil {
				return err
			}
			for _, source := range v.RegistrySources {
				if err := ValidateTagged(source); err != nil {
					return fmt.Errorf("manifest image %q has invalid registry source %q: %w", v.ImageRef, source, err)
				}
			}
			if seen[v.ImageRef] {
				return fmt.Errorf("duplicate image_ref %q", v.ImageRef)
			}
			seen[v.ImageRef] = true
		}
	}
	return nil
}

func ValidateTagged(ref string) error {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return errors.New("image_ref is required")
	}
	if strings.Contains(ref, "@sha256:") {
		return errors.New("image_ref must include a tag, not a digest")
	}
	if !strings.Contains(ref[strings.LastIndex(ref, "/")+1:], ":") {
		return fmt.Errorf("image_ref %q must include an explicit tag", ref)
	}
	return nil
}

func Parse(data []byte) (Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return m, err
	}
	if err := m.Validate(); err != nil {
		return m, err
	}
	if m.SHA256 != "" {
		want := strings.TrimPrefix(strings.ToLower(m.SHA256), "sha256:")
		if ComputeSHA256(m) != want {
			return m, errors.New("manifest sha256 mismatch")
		}
	}
	return m, nil
}

// ComputeSHA256 is the manifest's integrity hash: sha256 over its canonical
// JSON encoding with the sha256 field itself cleared.
func ComputeSHA256(m Manifest) string {
	m.SHA256 = ""
	canonical, _ := json.Marshal(m)
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}
