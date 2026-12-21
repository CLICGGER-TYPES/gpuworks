package store

import (
	"fmt"
	"path"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// A model's artifact identity is its source, source id (case insensitive),
// revision and artifact subfolder: what the unique index
// idx_model_source_id_casefold enforces.

// normalizeArtifactSubfolder validates and canonicalizes the artifact_subfolder
// key column so unsafe or non-canonical relative paths never enter the unique
// model identity index.
func normalizeArtifactSubfolder(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if strings.Contains(value, "\\") {
		return "", fmt.Errorf("model repository subfolder %q must use forward slashes", value)
	}
	clean := path.Clean(value)
	if clean == "." || clean == ".." || path.IsAbs(value) || clean != value || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("unsafe model repository subfolder %q", value)
	}
	return clean, nil
}

func normalizeModelIdentity(m *Model) {
	m.Source = strings.ToLower(strings.TrimSpace(m.Source))
	m.SourceID = strings.TrimSpace(m.SourceID)
	m.Revision = strings.TrimSpace(m.Revision)
	if subfolder, err := normalizeArtifactSubfolder(m.ArtifactSubfolder); err == nil {
		m.ArtifactSubfolder = subfolder
	}
}

// checkModelSubfolder reports a model whose artifact subfolder is not a
// valid path inside its repository.
func checkModelSubfolder(m *Model) error {
	_, err := normalizeArtifactSubfolder(m.ArtifactSubfolder)
	return err
}

func modelIdentityQuery(db *gorm.DB, m *Model) *gorm.DB {
	return db.Where("lower(source) = ? AND lower(source_id) = ? AND revision = ? AND artifact_subfolder = ?", strings.ToLower(m.Source), strings.ToLower(m.SourceID), m.Revision, m.ArtifactSubfolder)
}

// insertModel creates m unless its identity is taken. It returns m when it
// was created, or the model that holds the identity (left as it was) with
// created false, including when another insert won a race for it.
func (s *Store) insertModel(m *Model) (model *Model, created bool, err error) {
	normalizeModelIdentity(m)
	if err := checkModelSubfolder(m); err != nil {
		return nil, false, err
	}
	result := s.db.Clauses(clause.OnConflict{DoNothing: true}).Create(m)
	if result.Error != nil {
		return nil, false, result.Error
	}
	if result.RowsAffected > 0 {
		return m, true, nil
	}
	var existing Model
	if err := modelIdentityQuery(s.db, m).First(&existing).Error; err != nil {
		return nil, false, err
	}
	return &existing, false, nil
}

// FindOrCreateModel registers an immutable artifact without changing metadata
// that an earlier registration already committed. Unlike UpsertModel, this
// remains read-only for the winning row under every concurrent lookup timing.
func (s *Store) FindOrCreateModel(m *Model) (*Model, error) {
	model, _, err := s.insertModel(m)
	return model, err
}

// ModelRegisteredError is a registration refused because a model with the
// same artifact identity is already registered: Model is that one, left as
// it was.
type ModelRegisteredError struct{ Model *Model }

func (e *ModelRegisteredError) Error() string {
	return fmt.Sprintf("model %d is already registered as %s", e.Model.ID, e.Model.SourceID)
}

// RegisterModel creates a model for an artifact identity nobody has
// registered yet. Unlike UpsertModel, which refreshes the metadata of the row
// it finds (what a template import or a metadata refresh asks for), it never
// writes over an existing model: a second registration of the same identity,
// including one that loses a race to another, returns *ModelRegisteredError
// naming the model that holds it (GWKS-559).
func (s *Store) RegisterModel(m *Model) (*Model, error) {
	model, created, err := s.insertModel(m)
	if err != nil {
		return nil, err
	}
	if !created {
		return nil, &ModelRegisteredError{Model: model}
	}
	return model, nil
}
