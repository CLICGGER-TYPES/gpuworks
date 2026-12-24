package store

import (
	"context"
	"fmt"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
)

// mainAuditStorage keeps the audit events in the main database, in the table
// audit_events (ADR 0104 decision 11). An event is stored in the transaction
// of the write it records (appendAuditTx), and is a link of the hash chain
// (audit_chain.go, audit_verify.go).
type mainAuditStorage struct{ s *Store }

var (
	_ auditlog.Storage   = mainAuditStorage{}
	_ transactionalAudit = mainAuditStorage{}
	_ chainedAudit       = mainAuditStorage{}
)

// Capabilities are what this storage can do today.
func (mainAuditStorage) Capabilities() auditlog.Capabilities {
	return auditlog.Capabilities{Transactional: true, Chain: true}
}

// Append stores events in a transaction of their own, for what no business
// transaction records.
func (m mainAuditStorage) Append(ctx context.Context, events []auditlog.Event) error {
	return m.s.auditWriteTx(ctx, func(tx *gorm.DB) error {
		return m.s.appendAuditRows(tx, events)
	})
}

// auditWriteTx runs fn in a transaction that has the write lock before fn
// reads. SQLite lets a transaction that has already read wait for no lock: when
// another process holds it, or has committed since the read, the write fails
// at once instead of waiting out busy_timeout. While it waits for another
// process, SQLite does not see ctx end; busy_timeout is then the limit, as
// for every write.
func (s *Store) auditWriteTx(ctx context.Context, fn func(tx *gorm.DB) error) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("UPDATE cluster_identities SET id = id WHERE 0").Error; err != nil {
			return fmt.Errorf("take the write lock: %w", err)
		}
		return fn(tx)
	})
}

func (m mainAuditStorage) appendAuditTx(ctx context.Context, tx *gorm.DB, events []auditlog.Event) error {
	return m.s.appendAuditRows(tx.WithContext(ctx), events)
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
