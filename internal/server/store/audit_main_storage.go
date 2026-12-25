package store

import (
	"context"
	"errors"
	"fmt"
	"time"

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

const (
	// auditWriteLimit is the longest an audit write takes in all, the wait for
	// the store's one writer connection included.
	auditWriteLimit = time.Minute
	// auditLockStep is how long one attempt at the write lock waits before
	// takeWriteLock looks at the caller's context again.
	auditLockStep = 50 * time.Millisecond
)

// auditWriteTx runs fn in a transaction that has the write lock before fn
// reads. SQLite lets a transaction that has already read wait for no lock: when
// another process holds it, or has committed since the read, the write fails
// at once instead of waiting out busy_timeout.
//
// It ends with ctx, whatever it waits for. The transaction itself does not
// carry ctx once it has begun: database/sql closes the connection of a
// transaction whose context ends, and the one it opens instead lacks the
// settings OpenWith gave the writer.
func (s *Store) auditWriteTx(ctx context.Context, fn func(tx *gorm.DB) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	own, end := context.WithTimeout(context.WithoutCancel(ctx), auditWriteLimit)
	defer end()
	letGo := context.AfterFunc(ctx, end)
	defer letGo()
	err := s.db.WithContext(own).Transaction(func(tx *gorm.DB) error {
		if !letGo() {
			return ctx.Err()
		}
		if err := takeWriteLock(ctx, tx); err != nil {
			return fmt.Errorf("take the write lock: %w", err)
		}
		if err := fn(tx); err != nil {
			return err
		}
		return ctx.Err()
	})
	if ended := ctx.Err(); ended != nil && errors.Is(err, context.Canceled) {
		return ended // ctx ended own while the transaction waited to begin
	}
	return err
}

// takeWriteLock makes tx the writer, or fails when ctx ends or
// writerBusyTimeout is over before the lock is free. SQLite does not see ctx
// end while it waits for another process, so the wait is made of short ones.
// The connection has its own timeout back before the transaction ends.
func takeWriteLock(ctx context.Context, tx *gorm.DB) (err error) {
	if err := tx.Exec(busyTimeout(auditLockStep)).Error; err != nil {
		return err
	}
	defer func() { err = errors.Join(err, tx.Exec(busyTimeout(writerBusyTimeout)).Error) }()
	for began := elapsedClock(); ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := tx.Exec("UPDATE cluster_identities SET id = id WHERE 0").Error
		if err == nil || !(sqliteRuntimeDatabase{}).writerBusy(err) || time.Since(began) >= writerBusyTimeout {
			return err
		}
	}
}

func (m mainAuditStorage) appendAuditTx(ctx context.Context, tx *gorm.DB, events []auditlog.Event, retrySince time.Time) error {
	tx = tx.WithContext(ctx)
	if !retrySince.IsZero() {
		var err error
		if events, err = m.withoutStored(tx, events, retrySince); err != nil || len(events) == 0 {
			return err
		}
	}
	return m.s.appendAuditRows(tx, events)
}

// withoutStored is events without those an earlier attempt of the same request
// stored: its commit took effect, though its answer was lost. The events are
// normalized, so they compare as they are stored.
func (m mainAuditStorage) withoutStored(tx *gorm.DB, events []auditlog.Event, since time.Time) ([]auditlog.Event, error) {
	var left []auditlog.Event
	for _, e := range events {
		if e.RequestID != "" {
			stored, err := m.s.InTenant(TenantID(e.TenantID)).auditEventStored(tx, e, since)
			if err != nil {
				return nil, fmt.Errorf("look for the event of an earlier attempt: %w", err)
			}
			if stored {
				continue
			}
		}
		left = append(left, e)
	}
	return left, nil
}

// auditEventStored reports whether the tenant has an event since since with
// e's request id, action, object and result. It reads one object's range of the
// object index.
func (t *TenantStore) auditEventStored(tx *gorm.DB, e auditlog.Event, since time.Time) (bool, error) {
	var found []AuditEvent
	err := t.auditEvents(t.mark(tx)).Clauses(auditIndex("idx_audit_events_tenant_object_at")).Select(auditIDColumn).
		Where("object_kind IS ? AND object_id IS ? AND at >= ?", nullIfZero(e.ObjectKind), nullIfZero(e.ObjectID), since.UnixMilli()).
		Where("request_id = ? AND action = ? AND result = ?", e.RequestID, e.Action, e.Result).
		Limit(1).Find(&found).Error
	return len(found) > 0, err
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
