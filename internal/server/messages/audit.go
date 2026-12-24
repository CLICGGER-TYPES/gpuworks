package messages

// ErrorAuditRequired refuses to open a database that keeps audit events
// (the core marker "audit" at version 1 or above) with a build that does not
// record them: its writes would be missing from the record (ADR 0104
// decision 1). Params: marker, stored_version.
const ErrorAuditRequired = "AUDIT_REQUIRED"

// AuditRequired is the ErrorAuditRequired refusal of a database whose marker
// is at stored.
func AuditRequired(marker string, stored int) *ProductError {
	return NewProductError(ErrorAuditRequired,
		"this database keeps audit events and this build does not record them; run a build that records audit events",
		map[string]any{"marker": marker, "stored_version": stored})
}
