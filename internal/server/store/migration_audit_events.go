package store

import "gorm.io/gorm"

// AuditMarker is the core version marker of the audit events (ADR 0104
// decision 1). Migration 340 writes it at AuditMarkerVersion in the
// transaction that creates audit_events, so neither a release that does not
// know it (PLUGIN_STATE_TOO_NEW, from v26.12.0 on) nor a build that records
// no audit events (AUDIT_REQUIRED) makes writes the record lacks. A new
// encoding of the chained rows raises it. It is never deleted or lowered.
// compat.CoreMarkers lists it, and a test keeps the two equal.
const (
	AuditMarker        = "audit"
	AuditMarkerVersion = 1
)

// auditEventsDDL is audit_events as migration 340 creates it. The insert
// writes the id, not the database: an INTEGER PRIMARY KEY without
// AUTOINCREMENT is the rowid, which every index carries. An absent fact is
// NULL, never an empty string. The text limits are package auditlog's, in bytes.
// Every column takes one storage class: SQLite would keep any, and a value of
// another one can read as if it were unchanged (audit_row_read.go). There is no
// trigger: the conversion to a replicated database refuses unknown ones.
const auditEventsDDL = "CREATE TABLE `audit_events` (" +
	"`id` integer PRIMARY KEY," +
	"`at` integer NOT NULL," +
	"`tenant_id` integer NOT NULL," +
	"`actor_kind` text NOT NULL," +
	"`actor_user_id` integer," +
	"`actor_name` text NOT NULL," +
	"`on_behalf_of` text," +
	"`action` text NOT NULL," +
	"`object_kind` text," +
	"`object_id` text," +
	"`object_name` text," +
	"`result` text NOT NULL," +
	"`code` text," +
	"`retention_days_before` integer," +
	"`retention_days_after` integer," +
	"`request_id` text," +
	"`client_addr` text," +
	"`peer_addr` text," +
	"`credential_ref` text," +
	"`anchor_hash` blob," +
	"`hash_version` integer NOT NULL," +
	"`prev_hash` blob NOT NULL," +
	"`hash` blob NOT NULL," +
	"CONSTRAINT `chk_audit_events_types` CHECK (" +
	"typeof(id) = 'integer' AND typeof(at) = 'integer' AND typeof(tenant_id) = 'integer' AND " +
	"typeof(actor_kind) = 'text' AND typeof(actor_user_id) IN ('integer', 'null') AND " +
	"typeof(actor_name) = 'text' AND typeof(on_behalf_of) IN ('text', 'null') AND " +
	"typeof(action) = 'text' AND typeof(object_kind) IN ('text', 'null') AND " +
	"typeof(object_id) IN ('text', 'null') AND typeof(object_name) IN ('text', 'null') AND " +
	"typeof(result) = 'text' AND typeof(code) IN ('text', 'null') AND " +
	"typeof(retention_days_before) IN ('integer', 'null') AND typeof(retention_days_after) IN ('integer', 'null') AND " +
	"typeof(request_id) IN ('text', 'null') AND typeof(client_addr) IN ('text', 'null') AND " +
	"typeof(peer_addr) IN ('text', 'null') AND typeof(credential_ref) IN ('text', 'null') AND " +
	"typeof(anchor_hash) IN ('blob', 'null') AND typeof(hash_version) = 'integer' AND " +
	"typeof(prev_hash) = 'blob' AND typeof(hash) = 'blob')," +
	"CONSTRAINT `chk_audit_events_id` CHECK (id > 0)," +
	"CONSTRAINT `chk_audit_events_at` CHECK (at > 0)," +
	"CONSTRAINT `chk_audit_events_tenant_id` CHECK (tenant_id > 0)," +
	"CONSTRAINT `chk_audit_events_actor_kind` CHECK (actor_kind IN ('session', 'platform_token', 'api_key', 'system', 'extension', 'enrollment_token', 'cluster_member'))," +
	"CONSTRAINT `chk_audit_events_actor_user` CHECK (actor_user_id IS NULL OR (actor_user_id > 0 AND actor_kind IN ('session', 'platform_token', 'api_key')))," +
	"CONSTRAINT `chk_audit_events_result` CHECK (result IN ('ok', 'refused', 'failed'))," +
	"CONSTRAINT `chk_audit_events_code` CHECK ((result = 'ok') = (code IS NULL))," +
	"CONSTRAINT `chk_audit_events_anchor` CHECK ((action IN ('audit.trim', 'audit.trim_size')) = (anchor_hash IS NOT NULL))," +
	"CONSTRAINT `chk_audit_events_retention` CHECK ((retention_days_before IS NULL AND retention_days_after IS NULL) OR (action = 'audit.retention_set' AND result = 'ok'))," +
	"CONSTRAINT `chk_audit_events_hashes` CHECK (hash_version >= 1 AND length(prev_hash) = 32 AND length(hash) = 32 AND (anchor_hash IS NULL OR length(anchor_hash) = 32))," +
	"CONSTRAINT `chk_audit_events_text` CHECK (" +
	"length(CAST(actor_name AS BLOB)) <= 255 AND length(CAST(on_behalf_of AS BLOB)) <= 64 AND " +
	"length(CAST(action AS BLOB)) <= 128 AND length(CAST(object_kind AS BLOB)) <= 128 AND " +
	"length(CAST(object_id AS BLOB)) <= 128 AND length(CAST(object_name AS BLOB)) <= 255 AND " +
	"length(CAST(code AS BLOB)) <= 64 AND length(CAST(request_id AS BLOB)) <= 128 AND " +
	"length(CAST(client_addr AS BLOB)) <= 64 AND length(CAST(peer_addr AS BLOB)) <= 64 AND " +
	"length(CAST(credential_ref AS BLOB)) <= 64))"

// auditEventsIndexes are the indexes of ADR 0104 decision 8, by name: a
// tenant's list and time range; the start and end of the list of all tenants
// and of the export; one actor's events; a tenant's events by action and by
// object; and the events of one client address and of one credential. The last
// two hold only refusals and failures, which are few: a write that succeeds
// does not touch them, and a list of failures does not walk the time index.
var auditEventsIndexes = []struct{ name, on string }{
	{"idx_audit_events_tenant_at", "(`tenant_id`,`at`)"},
	{"idx_audit_events_at", "(`at`)"},
	{"idx_audit_events_actor_at", "(`actor_user_id`,`at`)"},
	{"idx_audit_events_tenant_action_at", "(`tenant_id`,`action`,`at`)"},
	{"idx_audit_events_tenant_object_at", "(`tenant_id`,`object_kind`,`object_id`,`at`)"},
	{"idx_audit_events_client_at", "(`client_addr`,`at`)"},
	{"idx_audit_events_credential_at", "(`credential_ref`,`at`)"},
	{"idx_audit_events_tenant_result_at", "(`tenant_id`,`result`,`at`) WHERE result <> 'ok'"},
	{"idx_audit_events_result_at", "(`result`,`at`) WHERE result <> 'ok'"},
}

// addAuditEvents creates audit_events with its indexes and writes the audit
// marker, in the migration's transaction. What an earlier run made is left
// alone.
func addAuditEvents(db *gorm.DB) error {
	if !db.Migrator().HasTable("audit_events") {
		if err := db.Exec(auditEventsDDL).Error; err != nil {
			return err
		}
	}
	for _, ix := range auditEventsIndexes {
		if err := db.Exec("CREATE INDEX IF NOT EXISTS `" + ix.name + "` ON `audit_events`" + ix.on).Error; err != nil {
			return err
		}
	}
	return writeCoreMarker(db, AuditMarker, AuditMarkerVersion)
}
