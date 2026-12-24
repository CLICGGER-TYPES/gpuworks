// Package auditlogtest holds the contract suite every auditlog.Storage passes,
// and Memory, an implementation for tests only. Memory has none of the
// optional capabilities, so it stands for a database other than the main one:
// events reach it after the commit, and it has no chain and no size limit.
package auditlogtest

import (
	"cmp"
	"context"
	"encoding/base64"
	"fmt"
	"slices"
	"sync"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
)

// Op is one of the three operations of a storage.
type Op int

const (
	OpAppend Op = iota
	OpQuery
	OpPrune
)

// Memory keeps events in memory. The zero value is ready to use.
type Memory struct {
	mu      sync.Mutex
	rows    []memoryRow
	lastSeq uint64
	fail    map[Op]error
	full    int // with fullErr, how many events there is room for
	fullErr error
	blocked map[Op]chan struct{} // calls of the operation wait until it is closed
}

type memoryRow struct {
	seq   uint64 // orders the events of one instant
	event auditlog.Event
}

var _ auditlog.Storage = (*Memory)(nil)

// Fail makes every later call of op return err and change nothing; a nil err
// repairs it.
func (m *Memory) Fail(op Op, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail == nil {
		m.fail = map[Op]error{}
	}
	m.fail[op] = err
}

// FailAppendAfter lets n more events be stored; an append that needs room for
// another one returns err and stores nothing. A nil err repairs it.
func (m *Memory) FailAppendAfter(n int, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.full, m.fullErr = len(m.rows)+n, err
}

// Block holds every later call of op until release is called or the call's
// context ends. A call whose context ends changes nothing.
func (m *Memory) Block(op Op) (release func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	gate := make(chan struct{})
	if m.blocked == nil {
		m.blocked = map[Op]chan struct{}{}
	}
	m.blocked[op] = gate
	return sync.OnceFunc(func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		close(gate)
		if m.blocked[op] == gate {
			delete(m.blocked, op)
		}
	})
}

// Events returns every event in the order it was appended.
func (m *Memory) Events() []auditlog.Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	events := make([]auditlog.Event, len(m.rows))
	for i, r := range m.rows {
		events[i] = copyEvent(r.event)
	}
	return events
}

func (m *Memory) Capabilities() auditlog.Capabilities { return auditlog.Capabilities{} }

func (m *Memory) Append(ctx context.Context, events []auditlog.Event) error {
	batch, err := auditlog.NormalizeBatch(events)
	if err != nil {
		return err
	}
	m.wait(ctx, OpAppend)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ready(ctx, OpAppend); err != nil {
		return err
	}
	if m.fullErr != nil && len(m.rows)+len(batch) > m.full {
		return m.fullErr
	}
	for _, e := range batch {
		m.lastSeq++
		m.rows = append(m.rows, memoryRow{seq: m.lastSeq, event: copyEvent(e)})
	}
	return nil
}

func (m *Memory) Query(ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
	if err := q.Validate(); err != nil {
		return auditlog.Page{}, err
	}
	after, err := readCursor(q.After, q.Order)
	if err != nil {
		return auditlog.Page{}, err
	}
	m.wait(ctx, OpQuery)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ready(ctx, OpQuery); err != nil {
		return auditlog.Page{}, err
	}
	var found []memoryRow
	for _, r := range m.rows {
		if matches(q, r.event) && (after == nil || inOrder(q.Order, *after, r) < 0) {
			found = append(found, r)
		}
	}
	slices.SortFunc(found, func(a, b memoryRow) int { return inOrder(q.Order, a, b) })
	var page auditlog.Page
	if len(found) > q.Limit {
		found = found[:q.Limit]
		page.Next = makeCursor(q.Order, found[q.Limit-1])
	}
	for _, r := range found {
		page.Events = append(page.Events, copyEvent(r.event))
	}
	return page, nil
}

// Prune removes the expired events in the order of their time. Events from the
// future stay: this storage has no order of its own that says what came later.
func (m *Memory) Prune(ctx context.Context, before, now int64, max int) (auditlog.Pruned, error) {
	if err := auditlog.CheckPrune(before, now, max); err != nil {
		return auditlog.Pruned{}, err
	}
	m.wait(ctx, OpPrune)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ready(ctx, OpPrune); err != nil {
		return auditlog.Pruned{}, err
	}
	var expired []memoryRow
	for _, r := range m.rows {
		if r.event.At < before {
			expired = append(expired, r)
		}
	}
	slices.SortFunc(expired, func(a, b memoryRow) int { return inOrder(auditlog.OldestFirst, a, b) })
	pruned := auditlog.Pruned{Events: min(len(expired), max), More: len(expired) > max}
	gone := map[uint64]bool{}
	for _, r := range expired[:pruned.Events] {
		gone[r.seq] = true
	}
	m.rows = slices.DeleteFunc(m.rows, func(r memoryRow) bool { return gone[r.seq] })
	return pruned, nil
}

// wait returns when op is not blocked, or when ctx ends.
func (m *Memory) wait(ctx context.Context, op Op) {
	m.mu.Lock()
	gate := m.blocked[op]
	m.mu.Unlock()
	if gate == nil {
		return
	}
	select {
	case <-gate:
	case <-ctx.Done():
	}
}

// ready is the state an operation meets, with mu held.
func (m *Memory) ready(ctx context.Context, op Op) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return m.fail[op]
}

func matches(q auditlog.Query, e auditlog.Event) bool {
	if tenant, one := q.Scope.TenantID(); one && e.TenantID != tenant {
		return false
	}
	return e.At >= q.From && (q.To == 0 || e.At < q.To) &&
		(q.ActorUserID == 0 || e.ActorUserID == q.ActorUserID) &&
		(q.Action == "" || e.Action == q.Action) &&
		(q.ObjectKind == "" || e.ObjectKind == q.ObjectKind) &&
		(q.ObjectID == "" || e.ObjectID == q.ObjectID) &&
		(q.Result == "" || e.Result == q.Result) &&
		(q.ClientAddr == "" || e.ClientAddr == q.ClientAddr) &&
		(q.CredentialRef == "" || e.CredentialRef == q.CredentialRef)
}

// inOrder compares two events in the order of a query.
func inOrder(order auditlog.Order, a, b memoryRow) int {
	c := cmp.Or(cmp.Compare(a.event.At, b.event.At), cmp.Compare(a.seq, b.seq))
	if order == auditlog.NewestFirst {
		return -c
	}
	return c
}

func makeCursor(order auditlog.Order, last memoryRow) auditlog.Cursor {
	return auditlog.Cursor(base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, "%d:%d:%d", order, last.event.At, last.seq)))
}

// readCursor returns the event a page starts after; nil for the first page.
func readCursor(c auditlog.Cursor, order auditlog.Order) (*memoryRow, error) {
	if c == "" {
		return nil, nil
	}
	text, err := base64.RawURLEncoding.DecodeString(string(c))
	if err != nil {
		return nil, auditlog.ErrCursorInvalid
	}
	var made auditlog.Order
	var last memoryRow
	if n, err := fmt.Sscanf(string(text), "%d:%d:%d", &made, &last.event.At, &last.seq); n != 3 || err != nil || made != order {
		return nil, auditlog.ErrCursorInvalid
	}
	return &last, nil
}

func copyEvent(e auditlog.Event) auditlog.Event {
	for _, days := range []**int{&e.RetentionDaysBefore, &e.RetentionDaysAfter} {
		if *days != nil {
			value := **days
			*days = &value
		}
	}
	return e
}
