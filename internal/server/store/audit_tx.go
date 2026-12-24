package store

import (
	"context"
	"fmt"
	"slices"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
)

// txRunner runs fn in one transaction and returns nil only when it committed:
// the wrapper a method already writes through, such as withBusinessWriteTx, or
// txOn. An audited write thus keeps its admission and its errors.
type txRunner func(ctx context.Context, fn func(tx *gorm.DB) error) error

// txOn is the runner of a plain transaction on db.
func txOn(db *gorm.DB) txRunner {
	return func(ctx context.Context, fn func(tx *gorm.DB) error) error {
		return db.WithContext(ctx).Transaction(fn)
	}
}

// auditedTx runs the management write fn through run and records its events
// (ADR 0104 decision 2). fn makes the write, names what it changed to rec and
// leaves everything that must wait for the commit to rec.afterCommit.
//
// The main database stores the events in the write's own transaction, as its
// last statements: the two commit or roll back together. Any other storage
// gets them once, after the commit is known and has taken effect in this
// process, so it can delay the caller by auditAppendLimit but neither undo the
// write nor hold up its effect; what it does not take is logged and counted.
//
// A store that keeps no audit events runs the same transaction and the same
// steps, and records nothing.
func (s *Store) auditedTx(ctx context.Context, a Audit, run txRunner, fn func(tx *gorm.DB, rec *auditTx) error) error {
	var rec *auditTx
	err := run(ctx, func(tx *gorm.DB) error {
		rec = &auditTx{s: s, audit: a} // each attempt has its own
		if err := fn(tx, rec); err != nil {
			return err
		}
		return rec.store(tx)
	})
	if err != nil {
		// Rolled back, or the outcome is unknown: nothing is claimed.
		return err
	}
	if rec != nil {
		rec.committed(ctx)
	}
	return nil
}

// auditTx collects what one attempt at a write has to say. It is used by the
// goroutine of the transaction only. The events of a write made of savepoints
// are recorded once each part is settled: rolling back to a savepoint does not
// take an event back.
type auditTx struct {
	s      *Store
	audit  Audit
	events []auditlog.Event
	apart  auditlog.Storage // takes the events after the commit; nil when they are stored
	same   bool
	after  []func()
}

// ok records that the write changed objs, one event each; none records
// nothing.
func (r *auditTx) ok(objs ...AuditObject) error {
	return r.record(auditlog.ResultOK, "", objs...)
}

// refused records that the write, which goes on, did not change obj for the
// reason code: an item of a batch.
func (r *auditTx) refused(code string, obj AuditObject) error {
	return r.record(auditlog.ResultRefused, code, obj)
}

// unchanged says that the write found nothing to change, so that a commit
// without an event is not taken for a forgotten one.
func (r *auditTx) unchanged() { r.same = true }

// afterCommit adds a step that runs once the write has committed, in the order
// added, whether or not the store keeps audit events: publishing the change,
// dropping a cache.
func (r *auditTx) afterCommit(fn func()) { r.after = append(r.after, fn) }

func (r *auditTx) record(result, code string, objs ...AuditObject) error {
	if !r.s.keepsAudit() {
		return nil
	}
	if r.s.audit.inner {
		return errAuditBound
	}
	at := time.Now().UTC()
	for _, obj := range objs {
		e, err := r.audit.event(at, obj, result, code)
		if err != nil {
			return err
		}
		r.events = append(r.events, e)
	}
	return nil
}

// store puts the events into tx, or keeps them for committed when the storage
// is not in the main database.
func (r *auditTx) store(tx *gorm.DB) error {
	if len(r.events) == 0 {
		return nil
	}
	storage, err := r.s.auditStorage()
	if err != nil {
		return err
	}
	inTx, ok := storage.(transactionalAudit)
	if !ok || !storage.Capabilities().Transactional {
		r.apart = storage
		return nil
	}
	for batch := range slices.Chunk(r.events, auditlog.MaxBatch) {
		if err := inTx.appendAuditTx(tx.Statement.Context, tx, batch, r.audit.retrySince); err != nil {
			return fmt.Errorf("record the audit events of the write: %w", err)
		}
	}
	return nil
}

// committed runs what waits for the commit. The append comes last: the write
// is in effect before a slow storage is waited for.
func (r *auditTx) committed(ctx context.Context) {
	if r.s.keepsAudit() && !r.s.audit.inner {
		switch {
		case len(r.events) > 0:
			r.audit.Mark.raise(auditMarkRecorded)
		case r.same:
			r.audit.Mark.raise(auditMarkUnchanged)
		}
	}
	for _, step := range r.after {
		step()
	}
	if r.apart != nil {
		_ = r.s.audit.appendApart(ctx, r.apart, r.audit, r.events) // logged and counted there
	}
}
