package store

import "gorm.io/gorm"

func migrateImagePDIPC(db *gorm.DB) error {
	m := db.Migrator()
	if !m.HasTable(&Image{}) || m.HasColumn(&Image{}, "PDIPC") {
		return nil
	}
	return m.AddColumn(&Image{}, "PDIPC")
}
