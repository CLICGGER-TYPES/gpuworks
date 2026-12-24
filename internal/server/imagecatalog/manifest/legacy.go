package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// The runner catalog generator identifies releases with a date and eight hex digits.
var publishedCatalogVersion = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}\.[0-9a-f]{8}$`)

// shortHashDigits is how much of the hash a short projection version shows,
// as many digits as a release's own catalog version.
const shortHashDigits = 8

// shortHashSchema is the first schema whose projection version is short.
// v26.12 and v26.13 servers refuse an uploaded projection of schema 3 to 7
// only when its version carries the full hash.
// compat: until v26.12 schema 3 needs the full hash; v26.13 needs schemas 3 to 7, so move this to v26.13 once that line is registered
const shortHashSchema = MooncakeSchema

// IsLegacyProjection recognizes the marked, lossy catalogs published for older readers.
func (m Manifest) IsLegacyProjection() bool {
	switch m.SchemaVersion {
	case 3, SelectionSchema, KVOffloadSchema, OmniSchema, CapabilitiesSchema, MooncakeSchema, PDIPCSchema:
	default:
		return false
	}
	marker := fmt.Sprintf("schema%d", m.SchemaVersion)
	if version, ok := strings.CutSuffix(m.CatalogVersion, "-"+marker); ok {
		return publishedCatalogVersion.MatchString(version)
	}
	// Schema 10+ and custom-version projections use <marker>.<SHA-256>, short
	// from shortHashSchema on; nightlies also published those in full.
	suffix, ok := strings.CutPrefix(m.CatalogVersion, marker+".")
	short := len(suffix) == shortHashDigits && m.SchemaVersion >= shortHashSchema
	if !ok || len(suffix) != sha256.Size*2 && !short {
		return false
	}
	_, err := hex.DecodeString(suffix)
	return err == nil
}

// PDIPCCatalog preserves the fields understood by schema 9 readers.
func PDIPCCatalog(body []byte) ([]byte, error) {
	return projectCatalog(body, PDIPCSchema)
}

// MooncakeCatalog preserves the fields understood by schema 8 readers.
func MooncakeCatalog(body []byte) ([]byte, error) {
	return projectCatalog(body, MooncakeSchema)
}

// CapabilitiesCatalog preserves the fields understood by schema 7 readers.
func CapabilitiesCatalog(body []byte) ([]byte, error) {
	return projectCatalog(body, CapabilitiesSchema)
}

// OmniCatalog preserves the fields understood by schema 6 readers.
func OmniCatalog(body []byte) ([]byte, error) {
	return projectCatalog(body, OmniSchema)
}

// KVOffloadCatalog preserves the fields understood by schema 5 readers.
func KVOffloadCatalog(body []byte) ([]byte, error) {
	return projectCatalog(body, KVOffloadSchema)
}

// SelectionCatalog preserves the fields understood by schema 4 readers.
func SelectionCatalog(body []byte) ([]byte, error) {
	return projectCatalog(body, SelectionSchema)
}

// LegacyCatalog keeps manual releases out of schema 3 automatic selection.
func LegacyCatalog(body []byte) ([]byte, error) {
	return projectCatalog(body, 3)
}

// projectCatalog writes the fields and version visible to the target reader.
// compat: until v26.12 schema 3 and 4 readers depend on these field omissions and stable projection versions
func projectCatalog(body []byte, schema int) ([]byte, error) {
	m, err := Parse(body)
	if err != nil || m.SchemaVersion <= schema {
		return body, err
	}
	measuredCatalog := m.SchemaVersion >= DownloadSizeSchema
	var newlyDeprecated []*ManifestVersion
	m.SchemaVersion = schema
	for _, series := range m.Series {
		for i := range series.Versions {
			v := &series.Versions[i]
			v.DownloadBytes = 0
			if schema < PDIPCSchema {
				v.Capabilities.PDIPC = nil
			}
			if schema < MooncakeSchema {
				v.Capabilities.Mooncake = nil
			}
			if schema < CapabilitiesSchema {
				v.Capabilities = ImageCapabilities{}
			}
			if schema < OmniSchema {
				v.VLLMOmni = nil
			}
			if schema < KVOffloadSchema {
				v.KVOffload = nil
			}
			if schema < SelectionSchema {
				if v.AutoSelect == "manual" && !v.Deprecated {
					v.Deprecated = true
					if measuredCatalog {
						v.DeprecatedSince = ""
						newlyDeprecated = append(newlyDeprecated, v)
					} else {
						v.DeprecatedSince = m.CatalogVersion
					}
				}
				v.AutoSelect = ""
				v.RegistryDigest = ""
			}
		}
	}
	m.Signature = ""
	marker := fmt.Sprintf("schema%d", m.SchemaVersion)
	if measuredCatalog {
		// Older readers compare the whole version, including a release date.
		// Hash only their view, before stamping newly deprecated manual rows.
		m.CatalogVersion = ""
		digest := ComputeSHA256(m)
		m.CatalogVersion = marker + "." + digest
		if schema >= shortHashSchema {
			m.CatalogVersion = marker + "." + digest[:shortHashDigits]
		}
		for _, v := range newlyDeprecated {
			v.DeprecatedSince = marker + "." + digest[:shortHashDigits]
		}
	} else if publishedCatalogVersion.MatchString(m.CatalogVersion) {
		m.CatalogVersion += "-" + marker
	} else {
		// A custom source version must still produce a recognizable projection.
		m.SHA256 = ""
		m.CatalogVersion = marker + "." + ComputeSHA256(m)
	}
	m.SHA256 = ComputeSHA256(m)
	body, err = json.MarshalIndent(m, "", "  ")
	return append(body, '\n'), err
}
