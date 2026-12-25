package store

import (
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The tenant handle on the metered card time (ADR 0103 decisions 1 and 2):
// a tenant's hour rows are written through its handle, the scheduling
// leader adding each minute's sample (metering_minute.go).

// cardTimeWriteBatch bounds the rows of one insert: nine columns a row
// stay well under SQLite's limit of bound parameters. A minute's chunk
// (cardTimeMinuteChunk) is smaller, so one chunk is one statement a tenant.
const cardTimeWriteBatch = 500

// cardTimeHourUpsert adds an hour row's counts to the row already there,
// once a minute: a row whose last_minute_ms is not below the minute's key
// holds that minute already and is left as it is, so a chunk of a minute
// written again adds nothing (ADR 0103 decision 2, amendment of
// 2026-12-10). Its conflict target is the primary key, tenant_id in it, so
// the row it adds to is always the same tenant's (ADR 0099 decision 3).
var cardTimeHourUpsert = clause.OnConflict{
	Columns: []clause.Column{{Name: "hour_ms"}, {Name: "tenant_id"}, {Name: "owner_account_id"}, {Name: "deployment_id"}, {Name: "gpu_model"}},
	DoUpdates: clause.Assignments(map[string]any{
		"card_ms":            gorm.Expr("card_ms + excluded.card_ms"),
		"whole_card_seconds": gorm.Expr("whole_card_seconds + excluded.whole_card_seconds"),
		"instance_seconds":   gorm.Expr("instance_seconds + excluded.instance_seconds"),
		"last_minute_ms":     gorm.Expr("excluded.last_minute_ms"),
	}),
	Where: clause.Where{Exprs: []clause.Expression{gorm.Expr("card_time_hourly.last_minute_ms < excluded.last_minute_ms")}},
}

// addCardTimeHours adds rows, every one of the tenant and of one minute, to
// its card time hours in tx; a row that holds the minute already keeps its
// counts.
func (t *TenantStore) addCardTimeHours(tx *gorm.DB, rows []CardTimeHourly) error {
	if len(rows) == 0 {
		return nil
	}
	return t.mark(tx).Clauses(cardTimeHourUpsert).CreateInBatches(&rows, cardTimeWriteBatch).Error
}
