// Package auditaccess reads the audit events for people (ADR 0104 decision
// 7): the read of one tenant and the read of the platform, each with the
// filters and the fields its readers may have, in pages whose cursors tell
// nothing about other tenants.
//
// It does not know who asks: a caller checks the right to read, and names the
// tenant, before it calls. It reads through auditlog.Reader, so it works with
// every audit storage, and it never imports store; store never imports it.
package auditaccess

import (
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// queryLimit is the longest one page may take. A storage that is slower
// answers with an error.
const queryLimit = 5 * time.Second

// Reader reads the audit events of one server.
type Reader struct {
	storage func() (auditlog.Reader, error)
	cursors *auth.Secretbox
	limit   time.Duration
}

// NewReader is a Reader of storage, which is asked for at each read
// (store.Store.AuditReader). The cursors are encrypted with a key made from
// the server's master secret for them alone, so every member of a cluster
// reads the others' cursors, and no other ciphertext of the server is one.
func NewReader(storage func() (auditlog.Reader, error), masterSecret string) (*Reader, error) {
	if masterSecret == "" {
		return nil, errors.New("empty master secret")
	}
	key, err := hkdf.Key(sha256.New, []byte(masterSecret), nil, "gpuworks audit cursor", 32)
	if err != nil {
		return nil, err
	}
	box, err := auth.NewSecretbox(string(key))
	if err != nil {
		return nil, err
	}
	return &Reader{storage: storage, cursors: box, limit: queryLimit}, nil
}

// TenantFilter chooses among the events of one tenant. An empty field does
// not filter. It has no address and no credential: a tenant sees them on its
// events, but only the platform searches by them.
type TenantFilter struct {
	From, To             time.Time // in [From, To), to the millisecond
	ActorUserID          uint
	Action, Result       string
	ObjectKind, ObjectID string // an ObjectID needs its ObjectKind
}

// PlatformFilter chooses among the events of all tenants, or of TenantID. The
// action and the object filter need a TenantID.
type PlatformFilter struct {
	TenantFilter
	TenantID                  uint // 0 for all tenants
	ClientAddr, CredentialRef string
}

// Tenant is a page of the tenant's events, newest first, and the cursor of the
// next page, which is empty on the last one. A limit of 0 is the default of
// auditlog. A filter, limit or cursor that cannot be used is
// messages.ErrorFieldInvalid with its field; a storage that fails or takes too
// long is messages.ErrorServiceUnavailable, never an empty page.
func (r *Reader) Tenant(ctx context.Context, tenant uint, f TenantFilter, cursor string, limit int) ([]dto.AuditEvent, string, error) {
	events, next, err := r.page(ctx, "tenant", auditlog.Tenant(tenant), PlatformFilter{TenantFilter: f}, cursor, limit)
	if err != nil {
		return nil, "", err
	}
	out := make([]dto.AuditEvent, len(events))
	for i := range events {
		out[i] = tenantEvent(&events[i])
	}
	return out, next, nil
}

// Platform is Tenant over all tenants, or over the one f names, for the
// platform's administrators.
func (r *Reader) Platform(ctx context.Context, f PlatformFilter, cursor string, limit int) ([]dto.PlatformAuditEvent, string, error) {
	scope := auditlog.AllTenants()
	if f.TenantID != 0 {
		scope = auditlog.Tenant(f.TenantID)
	}
	events, next, err := r.page(ctx, "platform", scope, f, cursor, limit)
	if err != nil {
		return nil, "", err
	}
	out := make([]dto.PlatformAuditEvent, len(events))
	for i := range events {
		e := &events[i]
		out[i] = dto.PlatformAuditEvent{AuditEvent: tenantEvent(e), TenantID: e.TenantID, PeerAddr: e.PeerAddr}
	}
	return out, next, nil
}

// page is both reads. read names which one it is, so that the cursor of one is
// not taken by the other.
func (r *Reader) page(ctx context.Context, read string, scope auditlog.Scope, f PlatformFilter, cursor string, limit int) ([]auditlog.Event, string, error) {
	storage, err := r.storage()
	if err != nil {
		return nil, "", err
	}
	q, err := f.query(scope, limit)
	if err != nil {
		return nil, "", err
	}
	tenant, one := scope.TenantID()
	bound, err := boundTo(read+":"+strconv.FormatUint(uint64(tenant), 10), q)
	if err != nil {
		return nil, "", err
	}
	if cursor != "" {
		if q.After, err = r.openCursor(cursor, bound); err != nil {
			return nil, "", err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, r.limit)
	defer cancel()
	page, err := storage.Query(ctx, q)
	switch {
	case errors.Is(err, auditlog.ErrCursorInvalid):
		return nil, "", cursorInvalid(err)
	case err != nil:
		return nil, "", messages.AuditUnavailable(err)
	}
	if one {
		// Every storage keeps to the scope; one that did not would show a
		// tenant the events of others. Which tenant it was is for the log.
		for i := range page.Events {
			if got := page.Events[i].TenantID; got != tenant {
				return nil, "", messages.AuditUnavailable(fmt.Errorf("the audit storage answered a query of tenant %d with an event of tenant %d", tenant, got))
			}
		}
	}
	next, err := r.sealCursor(page.Next, bound)
	if err != nil {
		return nil, "", err
	}
	return page.Events, next, nil
}

// query is f as a question for the storage. What the reader gave and cannot be
// asked is refused with the field that states it.
func (f PlatformFilter) query(scope auditlog.Scope, limit int) (auditlog.Query, error) {
	q := auditlog.Query{
		Scope: scope, ActorUserID: f.ActorUserID, Action: f.Action, Result: f.Result,
		ObjectKind: f.ObjectKind, ObjectID: f.ObjectID, ClientAddr: f.ClientAddr, CredentialRef: f.CredentialRef,
		Order: auditlog.NewestFirst, Limit: limit,
	}
	if !f.From.IsZero() {
		q.From = max(0, unixMilliUp(f.From)) // no event is older than 1970
	}
	if !f.To.IsZero() {
		q.To = unixMilliUp(f.To)
	}
	switch {
	case limit < 0 || limit > auditlog.MaxLimit:
		return q, messages.AuditFilterInvalid("limit", fmt.Sprintf("must be between 1 and %d", auditlog.MaxLimit), auditlog.ErrInvalidQuery)
	case !f.To.IsZero() && q.To <= 0:
		return q, messages.AuditFilterInvalid("to", "must be later than 1970", auditlog.ErrInvalidQuery)
	case !f.To.IsZero() && f.From.After(f.To):
		return q, messages.AuditFilterInvalid("from", "must not be later than to", auditlog.ErrInvalidQuery)
	case f.Result != "" && f.Result != auditlog.ResultOK && f.Result != auditlog.ResultRefused && f.Result != auditlog.ResultFailed:
		return q, messages.AuditFilterInvalid("result", "must be ok, refused or failed", auditlog.ErrInvalidQuery)
	case f.ObjectID != "" && f.ObjectKind == "":
		return q, messages.AuditFilterInvalid("object_id", "needs object_kind", auditlog.ErrInvalidQuery)
	case scope.All() && f.Action != "":
		return q, messages.AuditFilterInvalid("action", "needs tenant_id", auditlog.ErrFilterNeedsTenant)
	case scope.All() && f.ObjectKind != "":
		return q, messages.AuditFilterInvalid("object_kind", "needs tenant_id", auditlog.ErrFilterNeedsTenant)
	}
	return q, q.Validate()
}

// unixMilliUp is t in Unix milliseconds, rounded up: the events have whole
// milliseconds, so those at or after t are those at or after it.
func unixMilliUp(t time.Time) int64 {
	ms := t.UnixMilli()
	if t.Nanosecond()%int(time.Millisecond) != 0 {
		ms++
	}
	return ms
}

// tenantEvent is e as a tenant sees it: without the address of the platform's
// proxy, and without what only its storage knows of it.
func tenantEvent(e *auditlog.Event) dto.AuditEvent {
	out := dto.AuditEvent{
		ActorKind: e.ActorKind, ActorUserID: e.ActorUserID, ActorName: e.ActorName, OnBehalfOf: e.OnBehalfOf,
		Action: e.Action, ObjectKind: e.ObjectKind, ObjectID: e.ObjectID, ObjectName: e.ObjectName,
		Result: e.Result, Code: e.Code,
		RetentionDaysBefore: e.RetentionDaysBefore, RetentionDaysAfter: e.RetentionDaysAfter,
		RequestID: e.RequestID, ClientAddr: e.ClientAddr, CredentialRef: e.CredentialRef,
	}
	if e.At != 0 {
		at := time.UnixMilli(e.At).UTC()
		out.At = &at
	}
	return out
}
