package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Run with the tag the store's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'Audit' ./internal/server/store/

// damageUnchecked is damage by someone who turns the checks of the table off.
func damageUnchecked(t testing.TB, s *Store, statements ...string) {
	t.Helper()
	damage(t, s, slices.Concat([]string{"PRAGMA ignore_check_constraints = ON"}, statements, []string{"PRAGMA ignore_check_constraints = OFF"})...)
}

// auditFullEvents are events that together have a value in every column, all
// of tenant 1 and expired but the last.
func auditFullEvents() []auditlog.Event {
	full := auditEventAt(1, "2", 2)
	full.Result, full.Code = auditlog.ResultRefused, "ACTION_NOT_ALLOWED"
	full.OnBehalfOf, full.ObjectName, full.RequestID = "mcp", "qwen", "r1"
	full.ClientAddr, full.PeerAddr, full.CredentialRef = "192.0.2.1", "192.0.2.2", "ref-1"
	days := auditEventAt(1, "3", 3)
	days.Action, days.RetentionDaysBefore, days.RetentionDaysAfter = auditlog.ActionRetentionSet, ptr(180), ptr(30)
	return []auditlog.Event{auditEventAt(1, "1", 1), full, days, auditEventAt(1, "4", pruneNow)}
}

// otherClasses are the ways to keep the value of a column in another storage
// class, or in the class but not as what the column holds.
func otherClasses(name, class string) []string {
	asBlob := "CAST(" + name + " AS BLOB)"
	switch class {
	case auditPositive, auditInteger:
		return []string{asBlob, "'x'", "5.5", "1e300", "x''", "x'ff'"}
	case auditText:
		return []string{asBlob, "x''"}
	}
	return []string{"CAST(" + name + " AS TEXT)", "7", "5.5", "'x'"}
}

// Each column takes one storage class. A value of another one is refused, and
// with the checks turned off it is a break at its row and only there; the
// queries still list the row, and a prune deletes it and records the failure.
func TestAnAuditValueOfAnotherClassIsABreak(t *testing.T) {
	var columns []string
	if err := newAuditStore(t).DB().Raw("SELECT name FROM pragma_table_info('audit_events')").Scan(&columns).Error; err != nil {
		t.Fatal(err)
	}
	var named []string
	for _, c := range auditColumns {
		named = append(named, c.name)
	}
	if !slices.Equal(named, columns) {
		t.Fatalf("auditColumns are %v, the table has %v", named, columns)
	}
	type change struct {
		name, set string
		row       int
	}
	var changes []change
	for _, c := range auditColumns {
		if c.name == "id" || c.name == "anchor_hash" {
			continue // the rowid takes only integers; see TestAnAuditAnchorHashOfAnotherClassIsABreak
		}
		row := 2
		if strings.HasPrefix(c.name, "retention_") {
			row = 3
		}
		for _, value := range otherClasses(c.name, c.class) {
			changes = append(changes, change{c.name + " = " + value, c.name + " = " + value, row})
		}
	}
	changes = append(changes,
		// NULL and an empty BLOB are one value to the driver.
		change{"an empty anchor hash", "anchor_hash = x''", 2},
		change{"a fact where none was", "on_behalf_of = x''", 3},
		change{"a user id where none can be read", "actor_user_id = 'x'", 2},
		// Integers the Go types do not hold.
		change{"a negative tenant", "tenant_id = -1", 2},
		change{"a negative user id", "actor_user_id = -1", 2},
		change{"a negative time", "at = -1", 2},
	)
	for _, c := range changes {
		t.Run(c.name, func(t *testing.T) {
			s := newAuditStore(t)
			appendAudit(t, s, auditFullEvents()...)
			update := fmt.Sprintf("UPDATE audit_events SET %s WHERE id = %d", c.set, c.row)
			if err := s.DB().Exec(update).Error; err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
				t.Fatalf("%s = %v, want a check to refuse it", update, err)
			}
			damageUnchecked(t, s, update)

			want := []uint64{uint64(c.row)}
			if strings.HasPrefix(c.set, "hash = ") && !strings.Contains(c.set, "CAST") {
				want = append(want, uint64(c.row+1)) // the next row linked to the hash that is gone
			}
			check, err := s.VerifyAuditChain(t.Context(), nil, 0)
			if err != nil || !slices.Equal(check.Breaks, want) || !check.Done || check.Checked != 4 {
				t.Errorf("verification = %+v, %v; want breaks %v", check, err, want)
			}
			for _, order := range []auditlog.Order{auditlog.NewestFirst, auditlog.OldestFirst} {
				if n := len(auditPagesOf(t, s, auditlog.Query{Scope: auditlog.AllTenants(), Order: order, Limit: 1})); n != 4 {
					t.Errorf("order %d lists %d events, want 4", order, n)
				}
			}

			deleted, more := 0, true
			for calls := 0; more; calls++ {
				if calls == 10 {
					t.Fatal("the prune does not end")
				}
				pruned, err := (mainAuditStorage{s}).Prune(t.Context(), pruneBefore, pruneNow, 100)
				if err != nil {
					t.Fatalf("prune: %v", err)
				}
				deleted, more = deleted+pruned.Events, pruned.More
			}
			if deleted != 3 {
				t.Errorf("the prune deleted %d events, want 3", deleted)
			}
			check = verified(t, s)
			if len(check.Breaks) != 0 || len(check.FailedAnchors) != 1 || !check.Done {
				t.Errorf("verification after the prune = %+v, want only a failed anchor", check)
			}
		})
	}
}

// auditPagesOf follows the pages of q to the last.
func auditPagesOf(t testing.TB, s *Store, q auditlog.Query) []auditlog.Event {
	t.Helper()
	var events []auditlog.Event
	for range 50 {
		page, err := (mainAuditStorage{s}).Query(t.Context(), q)
		if err != nil {
			t.Fatalf("query after %q: %v", q.After, err)
		}
		events = append(events, page.Events...)
		if page.Next == "" {
			return events
		}
		q.After = page.Next
	}
	t.Fatal("the query does not end after 50 pages")
	return nil
}

func TestAnAuditAnchorHashOfAnotherClassIsABreak(t *testing.T) {
	for _, c := range []struct {
		set  string
		want []uint64
	}{
		{"CAST(anchor_hash AS TEXT)", []uint64{5}},
		{"NULL", []uint64{3, 5}},
		{"x''", []uint64{3, 5}},
	} {
		t.Run(c.set, func(t *testing.T) {
			s := newAuditStore(t)
			appendAudit(t, s, auditAt(1, 2, pruneNow, pruneNow)...)
			prune(t, s, 100)
			damageUnchecked(t, s, "UPDATE audit_events SET anchor_hash = "+c.set+" WHERE id = 5")
			if check := verified(t, s); !slices.Equal(check.Breaks, c.want) {
				t.Errorf("anchor_hash = %s: breaks %v, want %v", c.set, check.Breaks, c.want)
			}
		})
	}
}

// What a damaged row looks like in a list: it shows what can be read, stays in
// the list of all tenants, and is not in one its value no longer matches.
func TestAuditQueriesListADamagedRow(t *testing.T) {
	s := newAuditStore(t)
	appendAudit(t, s, auditFullEvents()...)
	damageUnchecked(t, s,
		"UPDATE audit_events SET tenant_id = CAST(tenant_id AS BLOB), actor_name = CAST(actor_name AS BLOB) WHERE id = 1",
		"UPDATE audit_events SET at = 'x' WHERE id = 2",
	)
	ids := func(q auditlog.Query) (out []string) {
		q.Limit = 1
		for _, e := range auditPagesOf(t, s, q) {
			out = append(out, e.ObjectID)
		}
		return out
	}
	one, all := auditlog.Tenant(1), auditlog.AllTenants()
	for name, c := range map[string]struct {
		q    auditlog.Query
		want []string
	}{
		"every tenant":               {auditlog.Query{Scope: all}, []string{"2", "4", "3", "1"}},
		"every tenant, oldest first": {auditlog.Query{Scope: all, Order: auditlog.OldestFirst}, []string{"1", "3", "4", "2"}},
		"the tenant":                 {auditlog.Query{Scope: one}, []string{"2", "4", "3"}},
		"from a time":                {auditlog.Query{Scope: one, From: 4}, []string{"2", "4"}},
		"up to a time":               {auditlog.Query{Scope: one, To: pruneNow}, []string{"3"}},
	} {
		if got := ids(c.q); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
	events := auditPagesOf(t, s, auditlog.Query{Scope: all, Order: auditlog.OldestFirst})
	if events[0].TenantID != 0 || events[0].ActorName != "kim" || events[3].At != 0 {
		t.Errorf("the damaged rows show tenant %d, actor %q and time %d; want 0, kim and 0", events[0].TenantID, events[0].ActorName, events[3].At)
	}
}

// Several rows without a time keep their pages apart, and the cursor of one
// that is gone is refused rather than read as the end.
func TestAuditPagesOverRowsWithoutATime(t *testing.T) {
	s := newAuditStore(t)
	appendAudit(t, s, auditEventsAcross(8, 1)...)
	damageUnchecked(t, s,
		"UPDATE audit_events SET at = 'x' WHERE id IN (2, 3)", "UPDATE audit_events SET at = x'' WHERE id = 4",
		"UPDATE audit_events SET at = 5.5 WHERE id = 5", "UPDATE audit_events SET at = -3 WHERE id = 6",
		"UPDATE audit_events SET id = -7 WHERE id = 7",
	)
	for _, limit := range []int{1, 2, 3} {
		var lists [2][]string
		for i, order := range []auditlog.Order{auditlog.OldestFirst, auditlog.NewestFirst} {
			for _, e := range auditPagesOf(t, s, auditlog.Query{Scope: auditlog.Tenant(1), Order: order, Limit: limit}) {
				lists[i] = append(lists[i], e.ObjectID)
			}
		}
		slices.Reverse(lists[1])
		if want := []string{"5", "4", "0", "6", "7", "1", "2", "3"}; !slices.Equal(lists[0], want) || !slices.Equal(lists[1], want) {
			t.Errorf("pages of %d: oldest first %v, newest first reversed %v; want %v", limit, lists[0], lists[1], want)
		}
	}
	gone := auditCursor{id: 99, rowOnly: true}.text(auditlog.OldestFirst)
	if _, err := (mainAuditStorage{s}).Query(t.Context(), auditlog.Query{Scope: auditlog.Tenant(1), Order: auditlog.OldestFirst, After: gone}); !errors.Is(err, auditlog.ErrCursorInvalid) {
		t.Errorf("the cursor of a row that is gone = %v, want ErrCursorInvalid", err)
	}
}

// A row whose id is not above 0 has no place in the chain. The verification
// says so with a 0, beside the gap it left, and neither the prune nor an
// append trips over it.
func TestAnAuditRowMovedOutOfTheChain(t *testing.T) {
	for _, id := range []int{0, -5} {
		t.Run(fmt.Sprint(id), func(t *testing.T) {
			s := newAuditStore(t)
			appendAudit(t, s, auditAt(1, 2, 3, pruneNow)...)
			damageUnchecked(t, s, fmt.Sprintf("UPDATE audit_events SET id = %d WHERE id = 2", id))
			check := verified(t, s)
			if !slices.Equal(check.Breaks, []uint64{0, 3}) || !check.Done || check.Start.ID != 1 {
				t.Errorf("id %d: verification = %+v, want breaks 0 and 3", id, check)
			}
			if got := prune(t, s, 100); got != (auditlog.Pruned{Events: 2}) {
				t.Errorf("id %d: prune = %+v, want 2 events", id, got)
			}
			appendAudit(t, s, auditAt(pruneNow)...)
			check = verified(t, s)
			if !slices.Equal(check.Breaks, []uint64{0}) || !slices.Equal(check.FailedAnchors, []uint64{5}) || check.Last.ID != 6 {
				t.Errorf("id %d: verification after the prune = %+v, want break 0 and the failed anchor 5", id, check)
			}
		})
		t.Run(fmt.Sprint(id, " alone"), func(t *testing.T) {
			only := newAuditStore(t)
			appendAudit(t, only, auditAt(1)...)
			damageUnchecked(t, only, fmt.Sprintf("UPDATE audit_events SET id = %d", id))
			if check := verified(t, only); !slices.Equal(check.Breaks, []uint64{0}) || !check.Done || check.Last != nil {
				t.Errorf("id %d alone: verification = %+v, want break 0", id, check)
			}
			if got := prune(t, only, 100); got != (auditlog.Pruned{}) {
				t.Errorf("id %d alone: prune = %+v, want nothing", id, got)
			}
			appendAudit(t, only, auditAt(pruneNow)...)
			if check := verified(t, only); !slices.Equal(check.Breaks, []uint64{0}) || check.Last.ID != 1 {
				t.Errorf("id %d alone: verification after an append = %+v, want break 0 and row 1", id, check)
			}
		})
	}
}

// A last row whose hash is no hash does not stop the appends: the next row
// links to 32 zero bytes, and only the damaged one is a break.
func TestAuditAppendsGoOnBehindAHashThatIsNone(t *testing.T) {
	for _, hash := range []string{"'x'", "x''", "7", "x'00'"} {
		t.Run(hash, func(t *testing.T) {
			s := newAuditStore(t)
			appendAudit(t, s, auditAt(1, 2)...)
			damageUnchecked(t, s, "UPDATE audit_events SET hash = "+hash+" WHERE id = 2")
			if err := (mainAuditStorage{s}).Append(t.Context(), auditAt(pruneNow)); err != nil {
				t.Errorf("append behind the hash %s: %v", hash, err)
				return
			}
			if row := storedAudit(t, s)[2]; !bytes.Equal(row.PrevHash, make([]byte, 32)) {
				t.Errorf("the row behind the hash %s links to %x", hash, row.PrevHash)
			}
			if check := verified(t, s); !slices.Equal(check.Breaks, []uint64{2}) {
				t.Errorf("breaks with the hash %s = %v, want 2", hash, check.Breaks)
			}
		})
	}
}

// An append or a prune that waits for another process ends with its context,
// by its deadline or because the caller gave up, and leaves the writer
// connection with the settings it was opened with.
func TestAnAuditWriteThatWaitsForAnotherProcessEndsWithItsContext(t *testing.T) {
	writes := map[string]func(context.Context, mainAuditStorage) error{
		"append": func(ctx context.Context, m mainAuditStorage) error { return m.Append(ctx, auditAt(pruneNow)) },
		"prune": func(ctx context.Context, m mainAuditStorage) error {
			_, err := m.Prune(ctx, pruneBefore, pruneNow, 10)
			return err
		},
	}
	ends := map[string]struct {
		context func() (context.Context, context.CancelFunc)
		want    error
	}{
		"deadline": {func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(t.Context(), 100*time.Millisecond)
		}, context.DeadlineExceeded},
		"canceled": {func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(100*time.Millisecond, cancel)
			return ctx, cancel
		}, context.Canceled},
	}
	for name, write := range writes {
		for how, end := range ends {
			t.Run(name+" "+how, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "gpuworks.db")
				s, other := openAuditStore(t, path), openAuditStore(t, path)
				appendAudit(t, s, auditAt(1, pruneNow)...)
				settings := func() (out [3]string) {
					for i, name := range []string{"busy_timeout", "synchronous", "journal_mode"} {
						if err := s.DB().Raw("PRAGMA " + name).Scan(&out[i]).Error; err != nil {
							t.Fatal(err)
						}
					}
					return out
				}
				before := settings()
				held := other.db.Begin()
				if err := errors.Join(held.Error, held.Exec("UPDATE cluster_identities SET id = id WHERE 0").Error); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := end.context()
				defer cancel()
				began := time.Now()
				err := write(ctx, mainAuditStorage{s})
				if took := time.Since(began); !errors.Is(err, end.want) || took > 2*time.Second {
					t.Errorf("the write ended after %v with %v, want %v soon after 100ms", took, err, end.want)
				}
				if err := held.Rollback().Error; err != nil {
					t.Fatal(err)
				}
				if after := settings(); after != before || after[0] != "5000" {
					t.Errorf("the writer connection has %v after the write, %v before it", after, before)
				}
				if rows := storedAudit(t, s); len(rows) != 2 {
					t.Errorf("%d rows after the write that ended, want 2", len(rows))
				}
				if err := write(t.Context(), mainAuditStorage{s}); err != nil {
					t.Errorf("the next write: %v", err)
				}
				if check := verified(t, s); len(check.Breaks) != 0 || len(check.FailedAnchors) != 0 {
					t.Errorf("verification = %+v, want an intact chain", check)
				}
			})
		}
	}
}

// A batch that holds a damaged row leaves an anchor that names the failure.
func TestAnAuditPruneOfADamagedRowLeavesAFailedAnchor(t *testing.T) {
	for _, set := range []string{"tenant_id = CAST(tenant_id AS BLOB)", "at = 'x'"} {
		t.Run(set, func(t *testing.T) {
			s := newAuditStore(t)
			appendAudit(t, s, auditAt(1, 2, 3, pruneNow)...)
			damageUnchecked(t, s, "UPDATE audit_events SET "+set+" WHERE id = 2")
			prune(t, s, 100)
			rows := storedAudit(t, s)
			if !slices.Equal(auditIDs(rows), []uint64{4, 5}) {
				t.Fatalf("%s: ids left = %v, want 4 and the anchor", set, auditIDs(rows))
			}
			if got := rows[1].event(); got.Result != auditlog.ResultFailed || got.Code != messages.ErrorAuditChainBroken || got.ObjectID != "3" {
				t.Errorf("%s: anchor = %+v, want failed with %s", set, got, messages.ErrorAuditChainBroken)
			}
		})
	}
}
