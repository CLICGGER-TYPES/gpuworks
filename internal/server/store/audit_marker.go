package store

import (
	"context"
	"database/sql"
	"fmt"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// checkAuditMarker refuses a database whose audit marker this build may not
// write under: PLUGIN_STATE_TOO_NEW when the marker is newer than this build
// reads, AUDIT_REQUIRED when the database keeps audit events and the build
// (audit false) records none. It only reads, and every path that opens or
// compares a schema calls it before it changes or judges anything: without
// it the unknown migration would be reported as a newer schema, or skipped.
func checkAuditMarker(db *gorm.DB, audit bool) error {
	stored, err := readStoredPluginMarkers(db)
	if err != nil {
		return fmt.Errorf("read the audit marker: %w", err)
	}
	for _, m := range stored {
		if m.Name == AuditMarker {
			return judgeAuditMarker(m, audit)
		}
	}
	return nil
}

// checkSourceAuditMarker is checkAuditMarker for a SQLite file read through
// database/sql: an import source, a backup or a restore image.
func checkSourceAuditMarker(ctx context.Context, db interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, audit bool) error {
	var tables int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'plugin_markers'`).Scan(&tables); err != nil {
		return fmt.Errorf("read the audit marker: %w", err)
	}
	if tables == 0 {
		return nil
	}
	var version int
	var writtenBy string
	if err := db.QueryRowContext(ctx, `SELECT coalesce(max(version), 0), coalesce(max(written_by), '') FROM plugin_markers WHERE name = ?`, AuditMarker).Scan(&version, &writtenBy); err != nil {
		return fmt.Errorf("read the audit marker: %w", err)
	}
	return judgeAuditMarker(extapi.Marker{Name: AuditMarker, Version: version, WrittenBy: writtenBy}, audit)
}

func judgeAuditMarker(stored extapi.Marker, audit bool) error {
	if err := extapi.CheckMarkers([]extapi.Marker{stored}, map[string]int{AuditMarker: AuditMarkerVersion}); err != nil {
		return err
	}
	if stored.Version >= 1 && !audit {
		return messages.AuditRequired(AuditMarker, stored.Version)
	}
	return nil
}
