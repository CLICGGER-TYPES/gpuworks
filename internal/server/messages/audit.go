package messages

// ErrorAuditRequired refuses to open a database that keeps audit events
// (the core marker "audit" at version 1 or above) with a build that does not
// record them: its writes would be missing from the record (ADR 0104
// decision 1). Params: marker, stored_version.
const ErrorAuditRequired = "AUDIT_REQUIRED"

// ErrorAuditNotEnabled answers what needs the audit events on a build that
// keeps none.
const ErrorAuditNotEnabled = "AUDIT_NOT_ENABLED"

// ErrorAuditStorageUnsupported answers what needs a capability the storage of
// the audit events lacks (ADR 0104 decision 11), never with an empty result.
// Params: capability.
const ErrorAuditStorageUnsupported = "AUDIT_STORAGE_UNSUPPORTED"

// AuditCapabilityChain is the capability param of a storage without the hash
// chain.
const AuditCapabilityChain = "chain"

// ErrorAuditChainBroken is the code of the event that records a prune whose
// rows did not link to the hash chain: they were changed or removed other than
// by the server.
const ErrorAuditChainBroken = "AUDIT_CHAIN_BROKEN"

// AuditNotEnabled is the ErrorAuditNotEnabled answer.
func AuditNotEnabled() *ProductError {
	return NewProductError(ErrorAuditNotEnabled, "this server does not keep audit events", nil)
}

// AuditStorageUnsupported is the ErrorAuditStorageUnsupported answer for the
// capability that is missing.
func AuditStorageUnsupported(capability string) *ProductError {
	return NewProductError(ErrorAuditStorageUnsupported,
		"the storage of the audit events does not support this: "+capability,
		map[string]any{"capability": capability})
}

// AuditFilterInvalid refuses a read of audit events for one of its parameters:
// a filter, the limit or the cursor. detail says what the field must be; it
// never repeats the value.
func AuditFilterInvalid(field, detail string, cause error) *ProductError {
	return WrapProductError(ErrorFieldInvalid, field+" "+detail, map[string]any{"field": field, "detail": detail}, cause)
}

// AuditUnavailable answers a read whose storage failed or took too long. The
// cause is for the log: it may name the database and what is in it, so the
// text does not repeat it.
func AuditUnavailable(cause error) *ProductError {
	return WrapProductError(ErrorServiceUnavailable, "the audit events cannot be read now", nil, cause)
}

// AuditRequired is the ErrorAuditRequired refusal of a database whose marker
// is at stored.
func AuditRequired(marker string, stored int) *ProductError {
	return NewProductError(ErrorAuditRequired,
		"this database keeps audit events and this build does not record them; run a build that records audit events",
		map[string]any{"marker": marker, "stored_version": stored})
}
