package store

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
)

// mainAuditStorage keeps the audit events in the main database, in the table
// audit_events (ADR 0104 decision 11). An event is stored in the transaction
// of the write it records (appendAuditTx).
type mainAuditStorage struct{ s *Store }

var (
	_ auditlog.Storage   = mainAuditStorage{}
	_ transactionalAudit = mainAuditStorage{}
)

// Capabilities are what this storage can do today.
func (mainAuditStorage) Capabilities() auditlog.Capabilities {
	return auditlog.Capabilities{Transactional: true}
}

// Append stores events in a transaction of their own, for what no business
// transaction records.
func (m mainAuditStorage) Append(ctx context.Context, events []auditlog.Event) error {
	return m.s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return m.s.appendAuditRows(tx, events)
	})
}

func (m mainAuditStorage) appendAuditTx(ctx context.Context, tx *gorm.DB, events []auditlog.Event) error {
	return m.s.appendAuditRows(tx.WithContext(ctx), events)
}

// Prune is not implemented yet and says so.
func (mainAuditStorage) Prune(_ context.Context, before, now int64, max int) (auditlog.Pruned, error) {
	if err := auditlog.CheckPrune(before, now, max); err != nil {
		return auditlog.Pruned{}, err
	}
	return auditlog.Pruned{}, errors.New("the main database does not prune audit events yet")
}

// auditRowOf is e, already normalized, as a row that is not in the chain yet.
func auditRowOf(e auditlog.Event) *AuditEvent {
	return &AuditEvent{
		At: e.At, TenantID: TenantID(e.TenantID),
		ActorKind: e.ActorKind, ActorUserID: nullIfZero(e.ActorUserID), ActorName: e.ActorName, OnBehalfOf: nullIfZero(e.OnBehalfOf),
		Action: e.Action, ObjectKind: nullIfZero(e.ObjectKind), ObjectID: nullIfZero(e.ObjectID), ObjectName: nullIfZero(e.ObjectName),
		Result: e.Result, Code: nullIfZero(e.Code),
		RetentionDaysBefore: e.RetentionDaysBefore, RetentionDaysAfter: e.RetentionDaysAfter,
		RequestID: nullIfZero(e.RequestID), ClientAddr: nullIfZero(e.ClientAddr), PeerAddr: nullIfZero(e.PeerAddr),
		CredentialRef: nullIfZero(e.CredentialRef),
	}
}

// event is the row without what belongs to this storage: its id and hashes.
func (row *AuditEvent) event() auditlog.Event {
	return auditlog.Event{
		At: row.At, TenantID: uint(row.TenantID),
		ActorKind: row.ActorKind, ActorUserID: zeroIfNull(row.ActorUserID), ActorName: row.ActorName, OnBehalfOf: zeroIfNull(row.OnBehalfOf),
		Action: row.Action, ObjectKind: zeroIfNull(row.ObjectKind), ObjectID: zeroIfNull(row.ObjectID), ObjectName: zeroIfNull(row.ObjectName),
		Result: row.Result, Code: zeroIfNull(row.Code),
		RetentionDaysBefore: row.RetentionDaysBefore, RetentionDaysAfter: row.RetentionDaysAfter,
		RequestID: zeroIfNull(row.RequestID), ClientAddr: zeroIfNull(row.ClientAddr), PeerAddr: zeroIfNull(row.PeerAddr),
		CredentialRef: zeroIfNull(row.CredentialRef),
	}
}

func nullIfZero[T comparable](v T) *T {
	var zero T
	if v == zero {
		return nil
	}
	return &v
}

func zeroIfNull[T any](v *T) T {
	if v == nil {
		var zero T
		return zero
	}
	return *v
}
