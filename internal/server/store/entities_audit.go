package store

// AuditEvent is one audit event kept in the main database (ADR 0104
// decision 1): a write that happened, or a write request that was refused or
// failed, with who made it, in which tenant, on what, and how it ended. Rows
// are only appended, and only retention deletes them (decision 6). Every row
// is a link of one hash chain over the whole installation (decision 9). The
// closed values and the length limits are package auditlog's.
//
// Ownership: tenant.
type AuditEvent struct {
	// ID is the position in the chain: the last row's id plus one, written by
	// the insert, never by the database.
	ID uint64 `gorm:"primaryKey;autoIncrement:false"`
	// At is when the action happened, in Unix milliseconds UTC.
	At int64 `gorm:"not null"`
	// TenantID is the tenant of the object (the default tenant for platform
	// data), or the caller's when the request was refused before an object
	// was known.
	TenantID TenantID `gorm:"not null"`
	// ActorUserID is set only for a session, a platform token or an API key.
	ActorKind   string `gorm:"not null"`
	ActorUserID *uint
	ActorName   string `gorm:"not null"`
	// OnBehalfOf is the agent that sent the request for the user; nil when
	// the user sent it.
	OnBehalfOf *string
	Action     string `gorm:"not null"`
	// The object, nil for an event without one.
	ObjectKind *string
	ObjectID   *string
	ObjectName *string
	// Code is the product code of a result that is not ok.
	Result string `gorm:"not null"`
	Code   *string
	// The retention days a change of the audit retention replaced and set.
	RetentionDaysBefore *int
	RetentionDaysAfter  *int
	RequestID           *string
	// PeerAddr is the socket peer when it is not the client itself.
	// CredentialRef names the credential used, never its secret or hash.
	ClientAddr    *string
	PeerAddr      *string
	CredentialRef *string
	// AnchorHash is the hash of the last row a cut of the oldest events
	// deleted, on the event that records the cut and only there.
	AnchorHash []byte
	// Hash is this row's link: SHA-256 over PrevHash and the row's encoding
	// at HashVersion.
	HashVersion int    `gorm:"not null"`
	PrevHash    []byte `gorm:"not null"`
	Hash        []byte `gorm:"not null"`
}

// TableName is the audit events table.
func (AuditEvent) TableName() string { return "audit_events" }
