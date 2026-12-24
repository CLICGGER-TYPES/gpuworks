package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
)

// Query reads a page through the index auditIndexFor names. Every index ends
// in at and carries the id, so the page comes in order without a sort, and a
// later page starts at its cursor.
//
// A row with a value of another class than its column's is listed as well: a
// text shows the bytes it holds, and a number that is none is absent (0). A
// filter does not match a value of another class. A time that is no positive
// integer keeps the place SQLite sorts it to: a text or a BLOB comes after
// every time. That such a row is damaged is for VerifyAuditChain to say.
func (m mainAuditStorage) Query(ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
	if err := q.Validate(); err != nil {
		return auditlog.Page{}, err
	}
	after, err := readAuditCursor(q.After, q.Order)
	if err != nil {
		return auditlog.Page{}, err
	}
	var rows []auditRowRead
	if tenant, one := q.Scope.TenantID(); one {
		rows, err = m.s.InTenant(TenantID(tenant)).auditRows(ctx, q, after)
	} else {
		rows, err = m.s.auditRowsAcrossTenants(ctx, q, after)
	}
	if err != nil {
		return auditlog.Page{}, fmt.Errorf("read audit events: %w", err)
	}
	var page auditlog.Page
	if len(rows) > q.Limit {
		rows = rows[:q.Limit]
		page.Next = auditCursorOf(rows[q.Limit-1]).text(q.Order)
	}
	for i := range rows {
		page.Events = append(page.Events, rows[i].event())
	}
	return page, nil
}

// auditRows are the tenant's audit events on the page of q after after.
func (t *TenantStore) auditRows(ctx context.Context, q auditlog.Query, after *auditCursor) ([]auditRowRead, error) {
	return readAuditQuery(t.auditEvents(t.reader().WithContext(ctx)), q, after)
}

// auditRowsAcrossTenants is auditRows of every tenant, for a query that asks
// for all of them in so many words (auditlog.AllTenants).
func (s *Store) auditRowsAcrossTenants(ctx context.Context, q auditlog.Query, after *auditCursor) ([]auditRowRead, error) {
	return readAuditQuery(acrossTenants(s.reader().WithContext(ctx)).auditEvents(), q, after)
}

// readAuditQuery reads from events, already limited to q's scope, the page
// after the cursor and one row more, which tells whether another page follows.
func readAuditQuery(events *gorm.DB, q auditlog.Query, after *auditCursor) ([]auditRowRead, error) {
	events = events.Session(&gorm.Session{})
	var placed any
	if after != nil && after.rowOnly {
		if err := events.Select("at").Where("id = ?", int64(after.id)).Row().Scan(&placed); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, auditlog.ErrCursorInvalid
			}
			return nil, err
		}
		if b, blob := placed.([]byte); blob && len(b) == 0 {
			placed = []byte{} // the driver reads an empty BLOB as nil, which is NULL
		}
	}
	return readAuditRows(selectAuditPage(events, q, after, placed))
}

// selectAuditPage narrows events to the page. placed is what a rowOnly
// cursor's row holds in at.
func selectAuditPage(events *gorm.DB, q auditlog.Query, after *auditCursor, placed any) *gorm.DB {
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
	order := "audit_events.at DESC, audit_events.id DESC"
	if q.Order == auditlog.OldestFirst {
		order = "audit_events.at, audit_events.id"
	}
	switch {
	case after == nil:
	case after.rowOnly && q.Order == auditlog.OldestFirst:
		events = events.Where("at >= ? AND (at > ? OR id > ?)", placed, placed, int64(after.id))
	case after.rowOnly:
		events = events.Where("at <= ? AND (at < ? OR id < ?)", placed, placed, int64(after.id))
	case q.Order == auditlog.OldestFirst:
		from = max(from, after.at)
		events = events.Where("(at > ? OR id > ?)", after.at, after.id)
	default:
		until = min(until, after.at)
		events = events.Where("(at < ? OR id < ?)", after.at, after.id)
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
//
// The filters a tenant may use (auditaccess.TenantFilter: all but the address
// and the credential) choose an index that starts with the tenant. Through any
// other, the time of the tenant's read would tell how many events of other
// tenants match. So one actor of a tenant is looked for among the tenant's
// events, not in the actor's index.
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
	case !tenant && q.ActorUserID != 0:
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

// auditCursor is the last event of a page. rowOnly is the cursor of a row
// whose time or id is no positive integer: it holds the id as stored, negative
// or not, and what is in at is read from the row.
type auditCursor struct {
	at      int64
	id      uint64
	rowOnly bool
}

func auditCursorOf(last auditRowRead) auditCursor {
	if last.At == 0 || last.ID == 0 {
		return auditCursor{id: uint64(last.Place), rowOnly: true}
	}
	return auditCursor{at: last.At, id: last.ID}
}

// text is the cursor for order: the order, at unless it is rowOnly, and id,
// in base64.
func (c auditCursor) text(order auditlog.Order) auditlog.Cursor {
	b := []byte{byte(order)}
	if !c.rowOnly {
		b = binary.BigEndian.AppendUint64(b, uint64(c.at))
	}
	b = binary.BigEndian.AppendUint64(b, c.id)
	return auditlog.Cursor(base64.RawURLEncoding.EncodeToString(b))
}

// readAuditCursor is the cursor a page starts after, nil for the first page.
func readAuditCursor(text auditlog.Cursor, order auditlog.Order) (*auditCursor, error) {
	if text == "" {
		return nil, nil
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(string(text))
	if err != nil || (len(b) != 17 && len(b) != 9) || b[0] != byte(order) {
		return nil, auditlog.ErrCursorInvalid
	}
	if len(b) == 9 {
		return &auditCursor{id: binary.BigEndian.Uint64(b[1:]), rowOnly: true}, nil
	}
	c := auditCursor{at: int64(binary.BigEndian.Uint64(b[1:])), id: binary.BigEndian.Uint64(b[9:])}
	if c.at <= 0 || c.id == 0 || c.id > math.MaxInt64 {
		return nil, auditlog.ErrCursorInvalid
	}
	return &c, nil
}
