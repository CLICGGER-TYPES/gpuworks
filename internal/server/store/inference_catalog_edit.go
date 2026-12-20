package store

import (
	"errors"
	"strconv"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// UpsertInferenceSpec is useful to user-template editors that save one spec
// at a time. JSON columns are validated before the write.
func (s *Store) UpsertInferenceSpec(spec *InferenceSpecRow) error {
	if spec == nil {
		return errors.New("inference spec is nil")
	}
	normalizeInferenceSpec(spec)
	if spec.ModelID == 0 || spec.Name == "" || spec.Engine == "" || spec.Image == "" || spec.Quantization == "" {
		return errors.New("inference spec requires model_id, name, engine, image, and quantization")
	}
	if err := validateCatalogJSON(spec); err != nil {
		return err
	}
	if spec.Source == "" {
		spec.Source = "user"
	}
	if spec.Source == CommunitySpecSource {
		return ErrCommunityReadOnly
	}
	if spec.Source != "user" {
		return errors.New("individual inference spec edits must use source=user")
	}
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := (CatalogOwner{}).check(tx, spec.ModelID); err != nil {
			return err
		}
		var protected int64
		if err := tx.Model(&InferenceSpecRow{}).Where("source = ? AND ((model_id = ? AND name = ?) OR id = ?)", CommunitySpecSource, spec.ModelID, spec.Name, spec.ID).Count(&protected).Error; err != nil {
			return err
		}
		if protected > 0 {
			return ErrCommunityReadOnly
		}
		return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "model_id"}, {Name: "source"}, {Name: "name"}}, UpdateAll: true}).Create(spec).Error
	}); err != nil {
		return err
	}
	s.Bus.PublishChange(InferenceTemplateTopic, strconv.FormatUint(uint64(spec.ModelID), 10), "")
	return nil
}
