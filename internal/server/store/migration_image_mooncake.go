package store

import "gorm.io/gorm"

func migrateImageMooncake(db *gorm.DB) error {
	m := db.Migrator()
	if !m.HasTable(&Image{}) || m.HasColumn(&Image{}, "MooncakeSupported") {
		return nil
	}
	return m.AddColumn(&Image{}, "MooncakeSupported")
}
