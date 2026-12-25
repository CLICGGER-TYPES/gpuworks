package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/opsstats/opsmodel"
)

// The actor kinds and results a caller of the store names; the full sets are
// package auditlog's.
const (
	AuditActorSession       = auditlog.ActorSession
	AuditActorPlatformToken = auditlog.ActorPlatformToken
	AuditActorExtension     = auditlog.ActorExtension

	AuditResultOK      = auditlog.ResultOK
	AuditResultRefused = auditlog.ResultRefused
	AuditResultFailed  = auditlog.ResultFailed
)

// The agents the API serves requests for, the values of Audit.OnBehalfOf it
// sets.
const (
	AuditByAssistant = "assistant"
	AuditByMCP       = "mcp"
)

// The sources the platform acts from by itself, a closed set: the actor names
// of SystemAudit (ADR 0104 decision 4).
const (
	AuditSourceAutomation        = "automation"
	AuditSourceResetPassword     = "reset_password"
	AuditSourceAdminSession      = "admin_session"
	AuditSourceSeed              = "seed"
	AuditSourcePluginMaintenance = "plugin_maintenance"
	AuditSourceHeldActions       = "held_actions"
	AuditSourceRetention         = "retention"
	AuditSourceRestore           = "restore"
)

var auditSources = []string{
	AuditSourceAutomation, AuditSourceResetPassword, AuditSourceAdminSession, AuditSourceSeed,
	AuditSourcePluginMaintenance, AuditSourceHeldActions, AuditSourceRetention, AuditSourceRestore,
}

// Audit is who makes a management write and how the request reached the server
// (ADR 0104 decision 2). The Store method that makes the write takes it as its
// first parameter after the context and records the event itself
// (auditedTx). The internal paths share unexported functions that take none,
// so their writes are never recorded as management writes. A store that keeps
// no audit events ignores it.
//
// Only the API's audit value of a request and SystemAudit make one: an empty
// one compiles, but names nobody.
type Audit struct {
	// Tenant is the caller's tenant. It files only an event without an
	// object, and the model a deployment registered
	// (RegisteredModelAuditObject); any other event goes where its object
	// belongs.
	Tenant TenantID
	// ActorUserID is set only for a session, a platform token or an API key.
	ActorKind   string
	ActorUserID uint
	ActorName   string
	// OnBehalfOf is the agent that sent the request for the user (the AuditBy
	// values); empty when the user sent it.
	OnBehalfOf string
	Action     string

	RequestID string
	// PeerAddr is set only when it is not ClientAddr.
	ClientAddr, PeerAddr, CredentialRef string

	// Mark tells the request what became of its events; nil outside a request.
	Mark *AuditMark

	// retrySince is when the request began, for a write that is made again
	// after a commit whose outcome is unknown (RetriedSince).
	retrySince time.Time
}

// SystemAudit is the Audit of the platform acting from one of the AuditSource
// values, without a request.
func SystemAudit(source, action string) Audit {
	return Audit{Tenant: DefaultTenantID, ActorKind: auditlog.ActorSystem, ActorName: source, Action: action}
}

// RetriedSince is a for a write that may be made again because the outcome of
// its commit is unknown. In the main database, an event is then not stored a
// second time when one with the same request id, action, object and result is
// there since began, when the request began. An event without a request id is
// always stored. Another storage needs no such check: there an event follows a
// commit that is known.
//
// A method that is made again must report ok even when it finds its value
// already there, not unchanged: the attempt before may have written it, and
// another storage has no event of that attempt.
func (a Audit) RetriedSince(began time.Time) Audit {
	a.retrySince = began
	return a
}

// event is a's event on obj, ready to store. What it refuses is a mistake of
// the code that made a or obj (auditlog.ErrInvalidEvent).
func (a Audit) event(at time.Time, obj AuditObject, result, code string) (auditlog.Event, error) {
	tenant, err := obj.filedIn(a.Tenant)
	if err != nil {
		return auditlog.Event{}, fmt.Errorf("%w: %w", auditlog.ErrInvalidEvent, err)
	}
	if a.ActorKind == auditlog.ActorSystem && !slices.Contains(auditSources, a.ActorName) {
		return auditlog.Event{}, fmt.Errorf("%w: unknown system source %q", auditlog.ErrInvalidEvent, a.ActorName)
	}
	batch, err := auditlog.NormalizeBatch([]auditlog.Event{{
		At: at.UnixMilli(), TenantID: uint(tenant),
		ActorKind: a.ActorKind, ActorUserID: a.ActorUserID, ActorName: a.ActorName, OnBehalfOf: a.OnBehalfOf,
		Action: a.Action, ObjectKind: obj.kind, ObjectID: obj.id, ObjectName: obj.name, Result: result, Code: code,
		RequestID: a.RequestID, ClientAddr: a.ClientAddr, PeerAddr: a.PeerAddr, CredentialRef: a.CredentialRef,
	}})
	if err != nil {
		return auditlog.Event{}, err
	}
	return batch[0], nil
}

// AuditMark is what one request reported about its writes. It only rises: not
// reported (the zero value), unchanged, recorded. The Store raises it once a
// transaction has committed, so a request that answers success with a mark
// that says neither has a write that forgot its event.
//
// Beside that it says whether a refusal or a failure of the request has been
// recorded, so that the middleware does not record the same one again.
type AuditMark struct {
	v     atomic.Uint32
	notOK atomic.Bool
}

const (
	auditMarkUnchanged uint32 = iota + 1
	auditMarkRecorded
)

// Recorded reports whether a write of the request has an event.
func (m *AuditMark) Recorded() bool { return m != nil && m.v.Load() == auditMarkRecorded }

// Unchanged reports whether the request's writes found nothing to change, and
// none recorded an event.
func (m *AuditMark) Unchanged() bool { return m != nil && m.v.Load() == auditMarkUnchanged }

// NoteNotOK says that the request's refusal or failure has been dealt with.
func (m *AuditMark) NoteNotOK() {
	if m != nil {
		m.notOK.Store(true)
	}
}

// NotOK reports whether NoteNotOK was called.
func (m *AuditMark) NotOK() bool { return m != nil && m.notOK.Load() }

// NoteUnchanged says that a write of the request found nothing to change. It
// does not hide an event that is there.
func (m *AuditMark) NoteUnchanged() { m.raise(auditMarkUnchanged) }

func (m *AuditMark) raise(to uint32) {
	if m == nil {
		return
	}
	for {
		was := m.v.Load()
		if was >= to || m.v.CompareAndSwap(was, to) {
			return
		}
	}
}

// auditAppendLimit is the longest a request waits, in all, for events stored
// apart from its write.
const auditAppendLimit = 2 * time.Second

// AppendAudit records an action whose effect is not in the main database (a
// call to a node or a cloud account, a file), after the effect. It is not
// called inside a transaction: it would wait for the writer its caller holds.
//
// It outlives the request's context and ends within auditAppendLimit. A
// failure is logged and counted here; the error is for a caller that has a use
// for it, and does not change the answer of an effect that has happened. An
// event is lost when the process ends between the effect and this call.
func (s *Store) AppendAudit(ctx context.Context, a Audit, obj AuditObject, result, code string) error {
	if !s.keepsAudit() {
		return nil
	}
	storage, err := s.auditStorage()
	if err != nil {
		return s.audit.counters.drop(ctx, a, AuditDropInvalid, 1, err)
	}
	e, err := a.event(time.Now().UTC(), obj, result, code)
	if err != nil {
		return s.audit.counters.drop(ctx, a, AuditDropInvalid, 1, err)
	}
	a.Mark.raise(auditMarkRecorded)
	if result != AuditResultOK {
		a.Mark.NoteNotOK()
	}
	return s.audit.appendApart(ctx, storage, a, []auditlog.Event{e})
}

// appendApart stores the events of something that has already happened, once:
// there is no second attempt and no queue. What is not stored is logged and
// counted. An append that ran out of time may have been stored after all.
func (st *auditState) appendApart(ctx context.Context, storage auditlog.Storage, a Audit, events []auditlog.Event) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditAppendLimit)
	defer cancel()
	left := len(events)
	for batch := range slices.Chunk(events, auditlog.MaxBatch) {
		if reason, err := appendOnce(ctx, storage, batch); err != nil {
			return st.counters.drop(ctx, a, reason, left, err)
		}
		left -= len(batch)
	}
	return nil
}

// appendOnce makes one attempt to store batch within ctx, and says why it
// failed. A storage that panics has failed: the write it comes after is in
// effect and keeps its answer, and the flusher goes on.
func appendOnce(ctx context.Context, storage auditlog.Storage, batch []auditlog.Event) (reason string, err error) {
	defer func() {
		if p := recover(); p != nil {
			reason, err = AuditDropFailed, fmt.Errorf("the audit storage panicked: %v\n%s", p, debug.Stack())
		}
	}()
	if err = storage.Append(ctx, batch); err == nil {
		return "", nil
	}
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
		return AuditDropTimeout, err
	}
	return AuditDropFailed, err
}

// Why an event of something that happened was not stored, a closed set. The
// last three are of what is limited or waits (audit_refusals.go).
const (
	AuditDropFailed  = "append_failed"
	AuditDropTimeout = "append_timeout"
	// AuditDropInvalid is a mistake of the code that recorded the event.
	AuditDropInvalid = "invalid"
	// AuditDropRateLimited: over the limits of one caller, tenant or group;
	// also the success of a public route (AppendPublicAudit).
	AuditDropRateLimited = "rate_limited"
	// AuditDropBufferFull: too many events waited for a slow storage.
	AuditDropBufferFull = "buffer_full"
	// AuditDropShutdown: still waiting when the store closed.
	AuditDropShutdown = "shutdown"
)

// auditDropReasons fixes the counter of each reason.
var auditDropReasons = [...]string{
	AuditDropFailed, AuditDropTimeout, AuditDropInvalid, AuditDropRateLimited, AuditDropBufferFull, AuditDropShutdown,
}

// auditCounters counts since the process started.
type auditCounters struct {
	dropped    [len(auditDropReasons)]atomic.Uint64
	unreported atomic.Uint64
}

func (c *auditCounters) count(reason string, n int) {
	c.dropped[slices.Index(auditDropReasons[:], reason)].Add(uint64(n))
}

// drop counts and logs n events that were not stored, and returns err.
func (c *auditCounters) drop(ctx context.Context, a Audit, reason string, n int, err error) error {
	c.count(reason, n)
	slog.ErrorContext(ctx, "audit events were not stored", "reason", reason, "events", n, "action", a.Action, "request_id", a.RequestID, "err", err)
	return err
}

// AuditCounters are the losses of the audit record since the process started.
type AuditCounters = opsmodel.AuditCounters

// AuditCounters returns the counters; false for a store that keeps no audit
// events.
func (s *Store) AuditCounters() (AuditCounters, bool) {
	if !s.keepsAudit() {
		return AuditCounters{}, false
	}
	c := s.audit.counters
	dropped := make(map[string]uint64, len(auditDropReasons))
	for i, reason := range auditDropReasons {
		dropped[reason] = c.dropped[i].Load()
	}
	return AuditCounters{Dropped: dropped, Unreported: c.unreported.Load()}, true
}

// KeepsAudit reports whether the store records audit events: whether this
// build has a module that enables them.
func (s *Store) KeepsAudit() bool { return s != nil && s.keepsAudit() }

// AuditUnreported counts and logs a request that route answered with success
// though none of its writes said what they changed (AuditMark): a mistake of
// the route's code. No event is stored for it, since nothing here knows
// whether the request changed anything, and the record cannot be corrected.
func (s *Store) AuditUnreported(ctx context.Context, route, requestID string) {
	if !s.KeepsAudit() {
		return
	}
	s.audit.counters.unreported.Add(1)
	slog.ErrorContext(ctx, "a successful management write reported no audit event", "route", route, "request_id", requestID)
}
