package store

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
)

// Query reads a page through the index auditIndexFor names. Every index ends
// in at and carries the id, so the page comes in order without a sort, and a
// later page starts at its cursor.
func (m mainAuditStorage) Query(ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
	if err := q.Validate(); err != nil {
		return auditlog.Page{}, err
	}
	after, err := readAuditCursor(q.After, q.Order)
	if err != nil {
		return auditlog.Page{}, err
	}
	var rows []AuditEvent
	if tenant, one := q.Scope.TenantID(); one {
		rows, err = m.s.InTenant(TenantID(tenant)).auditRows(ctx, auditPageOf(q, after))
	} else {
		rows, err = m.s.auditRowsAcrossTenants(ctx, auditPageOf(q, after))
	}
	if err != nil {
		return auditlog.Page{}, fmt.Errorf("read audit events: %w", err)
	}
	var page auditlog.Page
	if len(rows) > q.Limit {
		rows = rows[:q.Limit]
		last := rows[q.Limit-1]
		page.Next = auditCursor{at: last.At, id: last.ID}.text(q.Order)
	}
	for i := range rows {
		page.Events = append(page.Events, rows[i].event())
	}
	return page, nil
}

// auditRows are the tenant's audit events that page selects.
func (t *TenantStore) auditRows(ctx context.Context, page func(*gorm.DB) *gorm.DB) ([]AuditEvent, error) {
	var rows []AuditEvent
	err := t.auditEvents(t.reader().WithContext(ctx)).Scopes(page).Find(&rows).Error
	return rows, err
}

// auditRowsAcrossTenants is auditRows of every tenant, for a query that asks
// for all of them in so many words (auditlog.AllTenants).
func (s *Store) auditRowsAcrossTenants(ctx context.Context, page func(*gorm.DB) *gorm.DB) ([]AuditEvent, error) {
	var rows []AuditEvent
	err := acrossTenants(s.reader().WithContext(ctx)).auditEvents().Scopes(page).Find(&rows).Error
	return rows, err
}

// auditPageOf narrows a read, already limited to q's scope, to the page after
// the cursor and one row more, which tells whether another page follows.
func auditPageOf(q auditlog.Query, after *auditCursor) func(*gorm.DB) *gorm.DB {
	return func(events *gorm.DB) *gorm.DB { return selectAuditPage(events, q, after) }
}

func selectAuditPage(events *gorm.DB, q auditlog.Query, after *auditCursor) *gorm.DB {
	events = events.Clauses(auditIndexFor(q))
	if q.ActorUserID != 0 {
		events = events.Where("actor_user_id = ?", q.ActorUserID)
	}
	for _, f := range []struct{ column, value string }{
		{"action", q.Action}, {"object_kind", q.ObjectKind}, {"object_id", q.ObjectID}, {"result", q.Result},
		{"client_addr", q.ClientAddr}, {"credential_ref", q.CredentialRef},
	} {
		if f.value != "" {
			events = events.Where(f.column+" = ?", f.value)
		}
	}
	if q.Result != "" && q.Result != auditlog.ResultOK {
		// The partial indexes serve only a statement that repeats their
		// condition; SQLite does not derive it from a bound value.
		events = events.Where("result <> 'ok'")
	}
	// One bound at each end, the narrower of the range's and the cursor's:
	// with two, SQLite may start at the wider one and walk to the page.
	from, until := q.From, int64(math.MaxInt64)
	if q.To != 0 {
		until = q.To - 1
	}
	order := "at DESC, id DESC"
	if q.Order == auditlog.OldestFirst {
		order = "at, id"
	}
	if after != nil {
		if q.Order == auditlog.OldestFirst {
			from = max(from, after.at)
			events = events.Where("(at > ? OR id > ?)", after.at, after.id)
		} else {
			until = min(until, after.at)
			events = events.Where("(at < ? OR id < ?)", after.at, after.id)
		}
	}
	if from > 0 {
		events = events.Where("at >= ?", from)
	}
	if until != math.MaxInt64 {
		events = events.Where("at <= ?", until)
	}
	return events.Order(order).Limit(q.Limit + 1)
}

// auditIndexFor chooses the index of a query in a fixed order, the narrowest
// first: one object, one credential, one address, refusals or failures, one
// actor, one action, then the time alone. What the index does not cover is
// tested on the rows of its range. An object kind without an id has no index
// that keeps the order of time.
func auditIndexFor(q auditlog.Query) auditIndex {
	_, tenant := q.Scope.TenantID()
	switch {
	case tenant && q.ObjectID != "":
		return "idx_audit_events_tenant_object_at"
	case q.CredentialRef != "":
		return "idx_audit_events_credential_at"
	case q.ClientAddr != "":
		return "idx_audit_events_client_at"
	case tenant && q.Result != "" && q.Result != auditlog.ResultOK:
		return "idx_audit_events_tenant_result_at"
	case q.Result != "" && q.Result != auditlog.ResultOK:
		return "idx_audit_events_result_at"
	case q.ActorUserID != 0:
		return "idx_audit_events_actor_at"
	case tenant && q.Action != "":
		return "idx_audit_events_tenant_action_at"
	case tenant:
		return "idx_audit_events_tenant_at"
	}
	return "idx_audit_events_at"
}

// auditIndex makes a statement read its table through the index it names
// (INDEXED BY): the statement fails when the index cannot serve it, where the
// planner would read some other way.
type auditIndex string

// ModifyStatement puts the index after the table's name.
func (x auditIndex) ModifyStatement(st *gorm.Statement) {
	st.Clauses["FROM"] = clause.Clause{
		Name: "FROM", Expression: clause.From{},
		AfterExpression: clause.Expr{SQL: "INDEXED BY " + string(x)},
	}
}

// Build is there for GORM, which takes only expressions as clauses.
func (auditIndex) Build(clause.Builder) {}

// auditCursor is the last event of a page.
type auditCursor struct {
	at int64
	id uint64
}

// text is the cursor for order: the order, at and id, in base64.
func (c auditCursor) text(order auditlog.Order) auditlog.Cursor {
	b := []byte{byte(order)}
	b = binary.BigEndian.AppendUint64(b, uint64(c.at))
	b = binary.BigEndian.AppendUint64(b, c.id)
	return auditlog.Cursor(base64.RawURLEncoding.EncodeToString(b))
}

// readAuditCursor is the cursor a page starts after, nil for the first page.
func readAuditCursor(text auditlog.Cursor, order auditlog.Order) (*auditCursor, error) {
	if text == "" {
		return nil, nil
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(string(text))
	if err != nil || len(b) != 17 || b[0] != byte(order) {
		return nil, auditlog.ErrCursorInvalid
	}
	c := auditCursor{at: int64(binary.BigEndian.Uint64(b[1:])), id: binary.BigEndian.Uint64(b[9:])}
	if c.at <= 0 || c.id == 0 || c.id > math.MaxInt64 {
		return nil, auditlog.ErrCursorInvalid
	}
	return &c, nil
}
