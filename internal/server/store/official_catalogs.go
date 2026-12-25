package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// OfficialCatalogState is what the database knows about the two official
// catalogs beyond their rows (setting official_catalogs, read and written
// whole). Each catalog is last-import-wins (ADR 0040): the embedded catalogs
// are applied again only when the server build changes, so an online update
// or an upload survives a restart.
type OfficialCatalogState struct {
	// SeededBuild is the server build (version.String()) that last applied the
	// catalogs embedded in its binary.
	SeededBuild string `json:"seeded_build,omitempty"`
	// ImageCatalogVersion is the catalog_version of the system image catalog
	// last imported from any entry point: the embedded seed, the channel or an
	// upload. Nothing in the image rows records it.
	ImageCatalogVersion string `json:"image_catalog_version,omitempty"`
	// ImageCatalogDate comes from the signed channel entry, when present.
	ImageCatalogDate string `json:"image_catalog_date,omitempty"`
	// ImageCatalogUploaded is true when that catalog was uploaded by hand.
	// Its version cannot say so: an upload and a channel's earlier catalog
	// both differ from the channel's latest.
	ImageCatalogUploaded bool `json:"image_catalog_uploaded,omitempty"`
}

// officialCatalogsMu serializes the read-modify-write of the state row.
var officialCatalogsMu sync.Mutex

// OfficialCatalogState returns the recorded state; an absent row is the zero
// state, which makes the first start apply the embedded catalogs.
func (s *Store) OfficialCatalogState() (OfficialCatalogState, error) {
	officialCatalogsMu.Lock()
	defer officialCatalogsMu.Unlock()
	return s.readOfficialCatalogState()
}

// readOfficialCatalogState returns a read that fails as it is, so
// updateOfficialCatalogState writes nothing then instead of a state with the
// other catalogs' records dropped.
func (s *Store) readOfficialCatalogState() (OfficialCatalogState, error) {
	raw, err := s.LookupSetting(SettingOfficialCatalogs)
	if err != nil {
		return OfficialCatalogState{}, fmt.Errorf("read official catalogs state: %w", err)
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return OfficialCatalogState{}, nil
	}
	state, err := decodeOfficialCatalogState(raw)
	if err != nil {
		return OfficialCatalogState{}, InvalidSettingError(SettingOfficialCatalogs, err)
	}
	return state, nil
}

// decodeOfficialCatalogState reads the official_catalogs value: one JSON
// object of OfficialCatalogState.
func decodeOfficialCatalogState(raw string) (OfficialCatalogState, error) {
	var state OfficialCatalogState
	if isJSONNull(raw) || json.Unmarshal([]byte(raw), &state) != nil {
		return OfficialCatalogState{}, errors.New("official_catalogs must be a JSON object describing the official catalogs last applied")
	}
	return state, nil
}

func (s *Store) updateOfficialCatalogState(change func(*OfficialCatalogState)) error {
	officialCatalogsMu.Lock()
	defer officialCatalogsMu.Unlock()
	state, err := s.readOfficialCatalogState()
	if err != nil && !IsInvalidSetting(err) {
		return err
	}
	// An unreadable record is replaced as an absent one would be written:
	// keeping it would refuse every later import.
	change(&state)
	encoded, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return s.SetSetting(SettingOfficialCatalogs, string(encoded))
}

// RecordImageCatalogImport notes the catalog_version of an image catalog that
// was just imported, and whether it was uploaded by hand.
func (s *Store) RecordImageCatalogImport(catalogVersion string, uploaded bool) error {
	return s.RecordImageCatalogImportWithDate(catalogVersion, uploaded, "")
}

// RecordImageCatalogImportWithDate replaces the version and its display date
// together so a later upload or embedded seed cannot inherit a channel date.
func (s *Store) RecordImageCatalogImportWithDate(catalogVersion string, uploaded bool, date string) error {
	return s.updateOfficialCatalogState(func(state *OfficialCatalogState) {
		state.ImageCatalogVersion, state.ImageCatalogUploaded = strings.TrimSpace(catalogVersion), uploaded
		state.ImageCatalogDate = date
	})
}

// RecordEmbeddedCatalogsApplied notes that build applied its embedded catalogs.
func (s *Store) RecordEmbeddedCatalogsApplied(build string) error {
	return s.updateOfficialCatalogState(func(state *OfficialCatalogState) {
		state.SeededBuild = build
	})
}

// UpstreamInferencePackageDigest is the package the upstream inference specs
// were last reconciled from, which is the inference template catalog
// currently in force; empty when there are none. A reconcile stamps its
// digest on every spec it writes, and one that could read its catalog only
// in part leaves the rows it skipped on the digest they had
// (ReconcileInferenceCatalogKeeping), so the newest write names the catalog.
func (s *Store) UpstreamInferencePackageDigest() (string, error) {
	var digests []string
	if err := s.reader().Model(&InferenceSpecRow{}).
		Where("source = ? AND package_digest <> ''", "upstream").
		Group("package_digest").Order("MAX(updated_at) DESC, COUNT(*) DESC").
		Limit(1).Pluck("package_digest", &digests).Error; err != nil {
		return "", err
	}
	if len(digests) == 0 {
		return "", nil
	}
	return digests[0], nil
}
