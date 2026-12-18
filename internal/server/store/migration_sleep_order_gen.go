package store

import "gorm.io/gorm"

// addInstanceSleepOrderGen adds desired_sleep_gen and observed_sleep_gen to
// instances (migration 329). Existing rows default to 0, which the ledger
// treats under the pre-generation rule until a new sleep/wake order is issued
// and echoed by an agent advertising proto.CapSleepOrderGen.
func addInstanceSleepOrderGen(db *gorm.DB) error {
	if !db.Migrator().HasTable(&Instance{}) {
		return nil
	}
	for _, column := range []string{"DesiredSleepGen", "ObservedSleepGen"} {
		if db.Migrator().HasColumn(&Instance{}, column) {
			continue
		}
		if err := db.Migrator().AddColumn(&Instance{}, column); err != nil {
			return err
		}
	}
	return nil
}
