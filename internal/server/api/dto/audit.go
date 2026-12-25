package dto

import "time"

// AuditEvent is one audit event as its tenant reads it (ADR 0104): who did
// what to which object, from where, and how it ended. A fact the event does
// not have is left out. It has neither the id nor the hashes of the stored
// row, and not the address of the platform's proxy.
type AuditEvent struct {
	// At is left out only for a stored row whose time was damaged.
	At *time.Time `json:"at,omitempty"`
	// ActorName is empty when the name was not known. OnBehalfOf is what sent
	// the request for the actor.
	ActorKind   string `json:"actor_kind"`
	ActorUserID uint   `json:"actor_user_id,omitempty"`
	ActorName   string `json:"actor_name"`
	OnBehalfOf  string `json:"on_behalf_of,omitempty"`
	Action      string `json:"action"`
	ObjectKind  string `json:"object_kind,omitempty"`
	ObjectID    string `json:"object_id,omitempty"`
	ObjectName  string `json:"object_name,omitempty"`
	// Code is the product code of a result that is not ok.
	Result string `json:"result"`
	Code   string `json:"code,omitempty"`
	// The days a change of the audit retention replaced and set.
	RetentionDaysBefore *int   `json:"retention_days_before,omitempty"`
	RetentionDaysAfter  *int   `json:"retention_days_after,omitempty"`
	RequestID           string `json:"request_id,omitempty"`
	ClientAddr          string `json:"client_addr,omitempty"`
	// CredentialRef names the credential used; it is no secret.
	CredentialRef string `json:"credential_ref,omitempty"`
}

// PlatformAuditEvent is an AuditEvent as the platform's administrators read
// it: with its tenant, and with the address of the proxy that forwarded the
// request. TenantID is 0 only for a stored row whose tenant was damaged.
type PlatformAuditEvent struct {
	AuditEvent
	TenantID uint   `json:"tenant_id"`
	PeerAddr string `json:"peer_addr,omitempty"`
}
