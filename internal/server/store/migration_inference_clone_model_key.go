package store

import (
	"regexp"

	"gorm.io/gorm"
)

// Older native clones had no source column. Only recover generated names
// when a config with the same identity and nonempty weights corroborates
// the link. Shorter keys are processed first for copies of copies.
func addInferenceCloneModelKey(tx *gorm.DB) error {
	m := tx.Migrator()
	if !m.HasTable(&InferenceModel{}) {
		return nil
	}
	if !m.HasColumn(&InferenceModel{}, "CloneModelKey") {
		if err := m.AddColumn(&InferenceModel{}, "CloneModelKey"); err != nil {
			return err
		}
	}
	if !m.HasIndex(&InferenceModel{}, "CloneModelKey") {
		if err := m.CreateIndex(&InferenceModel{}, "CloneModelKey"); err != nil {
			return err
		}
	}
	suffix := regexp.MustCompile(`-copy(-[0-9]+)?$`)
	var candidates []InferenceModel
	if err := tx.Select("id", "model_id").Where("source = 'user' AND model_id LIKE '%-copy%' AND coalesce(clone_model_key, '') = ''").
		Order("length(model_id), model_id").Find(&candidates).Error; err != nil {
		return err
	}
	for _, copy := range candidates {
		parent := suffix.ReplaceAllString(copy.ModelID, "")
		if parent == copy.ModelID || parent == "" {
			continue
		}
		if err := tx.Exec(`UPDATE inference_models SET clone_model_key = (
			SELECT coalesce(nullif(p.clone_model_key,''), p.model_id) FROM inference_models p
			JOIN inference_specs s ON s.model_id = p.id AND s.source IN ('user','upstream')
			JOIN inference_specs c ON c.model_id = ? AND c.source = 'user' AND c.name = s.name
				AND c.engine = s.engine AND c.quantization = s.quantization
				AND c.weight_sources = s.weight_sources AND c.weight_sources NOT IN ('', '[]', 'null')
			WHERE p.model_id = ? AND NOT EXISTS (
				SELECT 1 FROM private_origins WHERE private_id IN (s.id, c.id)
			) LIMIT 1
		) WHERE id = ?`, copy.ID, parent, copy.ID).Error; err != nil {
			return err
		}
	}
	return nil
}
