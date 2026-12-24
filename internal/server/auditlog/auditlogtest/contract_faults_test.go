package auditlogtest

import (
	"context"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
)

type (
	queryFunc = func(*Memory, context.Context, auditlog.Query) (auditlog.Page, error)
	pruneFunc = func(*Memory, context.Context, int64, int64, int) (auditlog.Pruned, error)
)

// textFaults change, or compare loosely, the text they are given.
func textFaults() []fault {
	const roundTrip, cleaning, exact = "an event comes back as it was stored", "text is cleaned before it is stored", "a filter compares text byte for byte"
	reads := func(change func(*auditlog.Event)) faulty {
		return faulty{query: func(m *Memory, ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
			page, err := m.Query(ctx, q)
			for i := range page.Events {
				change(&page.Events[i])
			}
			return page, err
		}}
	}
	// loose compares the free text of the filters after folding it.
	loose := func(fold func(string) string) faulty {
		return faulty{query: func(m *Memory, ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
			asked := q
			q.ObjectID, q.ClientAddr, q.CredentialRef = "", "", ""
			page, err := m.Query(ctx, q)
			same := func(filter, value string) bool { return filter == "" || fold(filter) == fold(value) }
			page.Events = slices.DeleteFunc(page.Events, func(e auditlog.Event) bool {
				return !same(asked.ObjectID, e.ObjectID) || !same(asked.ClientAddr, e.ClientAddr) || !same(asked.CredentialRef, e.CredentialRef)
			})
			return page, err
		}}
	}
	return []fault{
		{"it cuts a name to 200 bytes", roundTrip, reads(func(e *auditlog.Event) {
			e.ObjectName = e.ObjectName[:min(len(e.ObjectName), 200)]
		})},
		{"it counts a limit in bytes and an identifier has fewer", roundTrip, reads(func(e *auditlog.Event) {
			e.ObjectID = e.ObjectID[:min(len(e.ObjectID), auditlog.MaxObjectID/4)]
		})},
		{"it keeps 0 days as no days", roundTrip, reads(func(e *auditlog.Event) {
			if e.RetentionDaysAfter != nil && *e.RetentionDaysAfter == 0 {
				e.RetentionDaysAfter = nil
			}
		})},
		{"it invents a name for an actor without one", roundTrip, reads(func(e *auditlog.Event) {
			if e.ActorName == "" {
				e.ActorName = "unknown"
			}
		})},
		{"it cuts a name inside a character", cleaning, reads(func(e *auditlog.Event) {
			if len(e.ObjectName) == 252 {
				e.ObjectName += wide[:3]
			}
		})},
		{"it ignores the case of a filter", exact, loose(strings.ToLower)},
		{"it ignores a space at the end of a filter", exact, loose(func(s string) string { return strings.TrimRight(s, " ") })},
	}
}

// stateFaults go wrong when something else happens at the same time, or in one
// of two places they keep.
func stateFaults() []fault {
	// waits looks at the context before it waits, and not again.
	waits := func(ctx context.Context) (context.Context, error) {
		return context.WithoutCancel(ctx), ctx.Err()
	}
	copies := &Memory{} // what the queries of one tenant read
	return []fault{
		{"it leaves half of a failed batch in the lists of the tenants", "a batch that fails halfway leaves nothing", faulty{
			append: func(m *Memory, ctx context.Context, events []auditlog.Event) error {
				err := m.Append(ctx, events)
				if err != nil {
					events = events[:len(events)/2]
				}
				_ = copies.Append(ctx, events)
				return err
			},
			query: tenantsRead(copies),
		}},
		{"its cursor counts the events before the page", "pages hold while events are appended and pruned", faulty{
			query: func(m *Memory, ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
				skip := 0
				if q.After != "" {
					order, count, _ := strings.Cut(string(q.After), ":")
					n, err := strconv.Atoi(count)
					if err != nil || order != strconv.Itoa(int(q.Order)) {
						return auditlog.Page{}, auditlog.ErrCursorInvalid
					}
					skip, q.After = n, ""
				}
				if err := q.Validate(); err != nil {
					return auditlog.Page{}, err
				}
				limit := q.Limit
				q.Limit = auditlog.MaxLimit
				page, err := m.Query(ctx, q)
				if err != nil {
					return auditlog.Page{}, err
				}
				events := page.Events[min(skip, len(page.Events)):]
				page = auditlog.Page{Events: events[:min(limit, len(events))]}
				if len(events) > limit {
					page.Next = auditlog.Cursor(strconv.Itoa(int(q.Order)) + ":" + strconv.Itoa(skip+limit))
				}
				return page, nil
			},
		}},
		{"its cursor names the tenant to go on with", "a cursor of another scope shows no event outside the query's", faulty{
			query: func(m *Memory, ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
				if tenant, rest, found := strings.Cut(string(q.After), "/"); found {
					n, err := strconv.Atoi(tenant)
					if err != nil {
						return auditlog.Page{}, auditlog.ErrCursorInvalid
					}
					if q.Scope = auditlog.Tenant(uint(n)); n == 0 {
						q.Scope = auditlog.AllTenants()
					}
					q.After = auditlog.Cursor(rest)
				}
				page, err := m.Query(ctx, q)
				if page.Next != "" {
					tenant, _ := q.Scope.TenantID()
					page.Next = auditlog.Cursor(strconv.Itoa(int(tenant))+"/") + page.Next
				}
				return page, err
			},
		}},
		{"it stores an event it already has only once", "equal events are separate events", faulty{
			append: func(m *Memory, ctx context.Context, events []auditlog.Event) error {
				batch, err := auditlog.NormalizeBatch(events)
				if err != nil {
					return err
				}
				batch = slices.DeleteFunc(batch, func(e auditlog.Event) bool {
					return slices.ContainsFunc(m.Events(), func(have auditlog.Event) bool { return reflect.DeepEqual(have, e) })
				})
				if len(batch) == 0 {
					return nil
				}
				return m.Append(ctx, batch)
			},
		}},
		{"it merges the equal events of one batch", "equal events are separate events", faulty{
			append: func(m *Memory, ctx context.Context, events []auditlog.Event) error {
				return m.Append(ctx, slices.CompactFunc(slices.Clone(events), func(a, b auditlog.Event) bool { return reflect.DeepEqual(a, b) }))
			},
		}},
		{"two appends at once write to the same place", "operations at the same time lose nothing", faulty{
			append: func(m *Memory, ctx context.Context, events []auditlog.Event) error {
				batch, err := auditlog.NormalizeBatch(events)
				if err != nil {
					return err
				}
				m.mu.Lock()
				rows, last := slices.Clone(m.rows), m.lastSeq
				m.mu.Unlock()
				time.Sleep(5 * time.Millisecond) // the way to the database and back
				for _, e := range batch {
					last++
					rows = append(rows, memoryRow{seq: last, event: e})
				}
				m.mu.Lock()
				defer m.mu.Unlock()
				m.rows, m.lastSeq = rows, last
				return nil
			},
		}},
		{"its query looks at the context only before it waits", "a query that waits ends with its context", faulty{
			query: func(m *Memory, ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
				ctx, err := waits(ctx)
				if err != nil {
					return auditlog.Page{}, err
				}
				return m.Query(ctx, q)
			},
		}},
		{"its prune looks at the context only before it waits", "a prune that waits ends with its context", faulty{
			prune: func(m *Memory, ctx context.Context, before, now int64, max int) (auditlog.Pruned, error) {
				ctx, err := waits(ctx)
				if err != nil {
					return auditlog.Pruned{}, err
				}
				return m.Prune(ctx, before, now, max)
			},
		}},
	}
}

// pruneFaults leave expired events behind.
func pruneFaults() []fault {
	const every, idle, everything = "prune removes every expired event and no other",
		"prune clears a tenant that has only expired events", "prune clears a storage that has only expired events"
	copies := &Memory{}
	// spares prunes without the rows it is told to keep.
	spares := func(keep func(rows []memoryRow, before int64) func(memoryRow) bool) pruneFunc {
		return func(m *Memory, ctx context.Context, before, now int64, max int) (auditlog.Pruned, error) {
			kept := keep(slices.Clone(m.rows), before)
			var spared []memoryRow
			m.rows = slices.DeleteFunc(m.rows, func(r memoryRow) bool {
				if kept(r) {
					spared = append(spared, r)
				}
				return kept(r)
			})
			pruned, err := m.Prune(ctx, before, now, max)
			m.rows = append(m.rows, spared...)
			return pruned, err
		}
	}
	return []fault{
		{"it prunes the list of all tenants and not theirs", every, faulty{
			append: func(m *Memory, ctx context.Context, events []auditlog.Event) error {
				if err := m.Append(ctx, events); err != nil {
					return err
				}
				return copies.Append(ctx, events)
			},
			query: tenantsRead(copies),
		}},
		{"it keeps the newest event of each tenant", idle, faulty{prune: spares(func(rows []memoryRow, _ int64) func(memoryRow) bool {
			newest := map[uint]uint64{}
			for _, r := range rows {
				newest[r.event.TenantID] = r.seq
			}
			return func(r memoryRow) bool { return newest[r.event.TenantID] == r.seq }
		})}},
		{"it passes over a tenant without a recent event", idle, faulty{prune: spares(func(rows []memoryRow, before int64) func(memoryRow) bool {
			recent := map[uint]bool{}
			for _, r := range rows {
				recent[r.event.TenantID] = recent[r.event.TenantID] || r.event.At >= before
			}
			return func(r memoryRow) bool { return !recent[r.event.TenantID] }
		})}},
		{"it keeps the newest event of all without a chain", everything, faulty{prune: spares(func(rows []memoryRow, _ int64) func(memoryRow) bool {
			return func(r memoryRow) bool { return len(rows) > 0 && r.seq == rows[len(rows)-1].seq }
		})}},
	}
}

// tenantsRead answers the queries of one tenant from copies.
func tenantsRead(copies *Memory) queryFunc {
	return func(m *Memory, ctx context.Context, q auditlog.Query) (auditlog.Page, error) {
		if _, one := q.Scope.TenantID(); one {
			return copies.Query(ctx, q)
		}
		return m.Query(ctx, q)
	}
}
