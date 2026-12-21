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

// IsLegacyProjection recognizes the marked, lossy catalogs published for older readers.
func (m Manifest) IsLegacyProjection() bool {
	switch m.SchemaVersion {
	case 3, SelectionSchema, KVOffloadSchema, OmniSchema, CapabilitiesSchema, MooncakeSchema:
	default:
		return false
	}
	marker := fmt.Sprintf("schema%d", m.SchemaVersion)
	if version, ok := strings.CutSuffix(m.CatalogVersion, "-"+marker); ok {
		return publishedCatalogVersion.MatchString(version)
	}
	// A projection of a catalog with a custom version is <marker>.<SHA-256>.
	suffix, ok := strings.CutPrefix(m.CatalogVersion, marker+".")
	if !ok || len(suffix) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(suffix)
	return err == nil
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

func projectCatalog(body []byte, schema int) ([]byte, error) {
	m, err := Parse(body)
	if err != nil || m.SchemaVersion <= schema {
		return body, err
	}
	m.SchemaVersion = schema
	for _, series := range m.Series {
		for i := range series.Versions {
			v := &series.Versions[i]
			v.Capabilities.PDIPC = nil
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
					v.DeprecatedSince = m.CatalogVersion
				}
				v.AutoSelect = ""
				v.RegistryDigest = ""
			}
		}
	}
	return projected(m)
}

// projected marks m, already rewritten to an older schema, as that schema's
// projection and seals it.
func projected(m Manifest) ([]byte, error) {
	m.Signature = ""
	marker := fmt.Sprintf("schema%d", m.SchemaVersion)
	if publishedCatalogVersion.MatchString(m.CatalogVersion) {
		m.CatalogVersion += "-" + marker
	} else {
		// A custom source version must still produce a recognizable projection.
		m.SHA256 = ""
		m.CatalogVersion = marker + "." + ComputeSHA256(m)
	}
	m.SHA256 = ComputeSHA256(m)
	body, err := json.MarshalIndent(m, "", "  ")
	return append(body, '\n'), err
}
