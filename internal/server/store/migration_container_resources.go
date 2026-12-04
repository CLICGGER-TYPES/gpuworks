package store

import "gorm.io/gorm"

// addContainerResourceLimits adds the container CPU and memory limits a
// deployment and a template spec state (ADR 0121). Existing rows state
// nothing, which is 0: inherit the layer below, so no running deployment
// changes limits on upgrade.
func addContainerResourceLimits(db *gorm.DB) error {
	for _, model := range []any{&Deployment{}, &InferenceSpecRow{}} {
		if !db.Migrator().HasTable(model) {
			continue
		}
		for _, field := range []string{"CPULimitMillis", "MemoryLimitBytes"} {
			if db.Migrator().HasColumn(model, field) {
				continue
			}
			if err := db.Migrator().AddColumn(model, field); err != nil {
				return err
			}
		}
	}
	return nil
}
