package store

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

// TemplateRepository returns the persisted configuration, including the
// historical public trust roots needed to redeploy an imported template.
func (s *Store) TemplateRepository(ctx context.Context) (string, error) {
	return s.LookupSettingContext(ctx, SettingTemplateRepository)
}

// SaveTemplateRepository serializes a settings change with the three verified
// stream heads and all release bindings. A concurrent refresh fails the CAS.
func (s *Store) SaveTemplateRepository(ctx context.Context, change marketstate.RepositoryChange) error {
	err := s.withBusinessWriteTx(ctx, func(tx *gorm.DB) error {
		var prior Setting
		err := tx.First(&prior, "key = ?", string(SettingTemplateRepository)).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if prior.Value != change.Previous || change.Next == "" {
			return ErrCommunityConflict
		}
		if len(change.Material) > 0 {
			if len(change.Material) != 3 {
				return ErrCommunityConflict
			}
			current, err := compareCommunityHeads(tx, change.HubID, change.Seen)
			if err != nil {
				return err
			}
			for i, stream := range []string{"keys", "revocations", "index"} {
				next := &change.Material[i]
				if next.Stream != stream {
					return ErrCommunityConflict
				}
				var pins []marketstate.Binding
				if stream == "index" {
					pins = change.Pins
				}
				if err = acceptMaterial(tx, change.HubID, current, next, pins); err != nil {
					return err
				}
			}
		}
		return saveBusinessSetting(tx, SettingTemplateRepository, change.Next)
	})
	if err == nil && s.Bus != nil {
		s.Bus.PublishChange("setting", string(SettingTemplateRepository), "updated")
	}
	return err
}
