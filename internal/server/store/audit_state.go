package store

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// auditState says whether a Store records audit events (ADR 0104). It has
// three values:
//
//   - off, the nil pointer and so the zero value of storeState: the store
//     records nothing and its database has no audit table;
//   - on: a store OpenWith returned with OpenOptions.Audit;
//   - bound: a store made inside another store's transaction or over its
//     pools, which must not record events of its own. What such a store
//     changes is recorded by the store that made it.
type auditState struct {
	// storage keeps the events; nil is the main database.
	storage  auditlog.Storage
	inner    bool
	counters *auditCounters // shared with the stores bound from this one
	refusals *auditRefusals // nil in a bound store, which records nothing
}

// newAuditState is the state of a store opened with o.
func newAuditState(o OpenOptions) *auditState {
	if !o.Audit {
		return nil
	}
	counters := &auditCounters{}
	return &auditState{storage: o.AuditStorage, counters: counters, refusals: newAuditRefusals(counters)}
}

// close gives the waiting refusals their last attempt. The store's pools are
// still open.
func (a *auditState) close() {
	if a != nil && a.refusals != nil {
		a.refusals.close()
	}
}

func (a *auditState) enabled() bool { return a != nil }

// bound is the state of a store made from one in state a: off stays off.
func (a *auditState) bound() *auditState {
	if a == nil {
		return nil
	}
	return &auditState{storage: a.storage, inner: true, counters: a.counters}
}

// keepsAudit reports whether s's database keeps audit events. A Store built
// by hand without shared state keeps none.
func (s *Store) keepsAudit() bool { return s.storeState != nil && s.audit.enabled() }

// auditStorage is where s's audit events are.
func (s *Store) auditStorage() (auditlog.Storage, error) {
	switch {
	case !s.keepsAudit():
		return nil, messages.AuditNotEnabled()
	case s.audit.inner:
		return nil, errAuditBound
	case s.audit.storage != nil:
		return s.audit.storage, nil
	}
	return mainAuditStorage{s}, nil
}

// AuditReader reads s's audit events, wherever they are kept. Its value has no
// other method, so no reader reaches the storage's Append or Prune. A store
// that keeps no audit events answers messages.ErrorAuditNotEnabled.
func (s *Store) AuditReader() (auditlog.Reader, error) {
	storage, err := s.auditStorage()
	if err != nil {
		return nil, err
	}
	return auditReader{storage}, nil
}

type auditReader struct{ storage auditlog.Storage }

func (r auditReader) Capabilities() auditlog.Capabilities { return r.storage.Capabilities() }

func (r auditReader) Query(ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
	return r.storage.Query(ctx, q)
}

var errAuditBound = errors.New("a store inside another one's transaction does not use the audit storage; the store that made it records the events")

// transactionalAudit is what a storage that declares Transactional must also
// be: one that writes on the business transaction's own handle. With a time in
// retrySince it leaves out the events the same request has stored since then
// (Audit.RetriedSince).
type transactionalAudit interface {
	appendAuditTx(ctx context.Context, tx *gorm.DB, events []auditlog.Event, retrySince time.Time) error
}

// validateAudit refuses audit options no store can honour.
func (o OpenOptions) validateAudit() error {
	if o.AuditStorage == nil {
		return nil
	}
	if !o.Audit {
		return errors.New("an audit storage was given to a store that keeps no audit events")
	}
	if _, ok := o.AuditStorage.(chainedAudit); o.AuditStorage.Capabilities().Chain && !ok {
		return errors.New("the audit storage declares a hash chain, but it cannot verify one")
	}
	if _, ok := o.AuditStorage.(transactionalAudit); o.AuditStorage.Capabilities().Transactional && !ok {
		return errors.New("the audit storage declares that it appends in the business transaction, but it cannot take one")
	}
	return nil
}

// ValidateRuntime refuses options no runtime open can honour, before anything
// is opened. The replicated database does not keep audit events yet.
func (o OpenOptions) ValidateRuntime() error {
	if err := validateMigrationSets(o.Extensions); err != nil {
		return err
	}
	if o.Audit && o.Backend.Replicated() {
		return errors.New("audit events are not supported on the replicated database yet")
	}
	return o.validateAudit()
}
