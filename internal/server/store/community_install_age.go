package store

import (
	"context"
	"errors"

	"gorm.io/gorm"
)

// PredatesTemplateMarket reports whether this installation was in use before
// it had a template market: its oldest account was created before the market's
// tables were. A new installation applies every migration before it creates
// its first account, so the answer stays the same across restarts and needs
// no record of its own.
func (s *Store) PredatesTemplateMarket(ctx context.Context) (bool, error) {
	db := s.db.WithContext(ctx)
	var market SchemaMigration
	err := db.First(&market, "name = ?", communityCatalogMarker).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var oldest User
	err = acrossTenants(db).users().Select("id", "created_at").Order("id").First(&oldest).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return oldest.CreatedAt.Before(market.AppliedAt), nil
}
