package store

import "gorm.io/gorm"

func addInferenceSpecCatalogOrigin(db *gorm.DB) error {
	if !db.Migrator().HasTable(&InferenceSpecRow{}) {
		return nil
	}
	for _, field := range []string{"CatalogChannel", "CatalogVersion"} {
		if !db.Migrator().HasColumn(&InferenceSpecRow{}, field) {
			if err := db.Migrator().AddColumn(&InferenceSpecRow{}, field); err != nil {
				return err
			}
		}
	}
	return nil
}
