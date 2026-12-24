package store

import (
	"bytes"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Run with the tag the store's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'Audit' ./internal/server/store/

const (
	pruneNow    = auditTestTime
	pruneBefore = pruneNow - 1000
	farAhead    = pruneNow + 365*24*3600*1000
)

// auditAt is one event at each of the times, about "1", "2" and so on.
func auditAt(times ...int64) []auditlog.Event {
	events := make([]auditlog.Event, len(times))
	for i, at := range times {
		events[i] = auditEventAt(uint(i%2+1), fmt.Sprint(i+1), at)
	}
	return events
}

func prune(t testing.TB, s *Store, max int) auditlog.Pruned {
	t.Helper()
	pruned, err := (mainAuditStorage{s}).Prune(t.Context(), pruneBefore, pruneNow, max)
	if err != nil {
		t.Fatal(err)
	}
	return pruned
}

func auditIDs(rows []AuditEvent) (ids []uint64) {
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	return ids
}

func verified(t testing.TB, s *Store) AuditChainCheck {
	t.Helper()
	check, err := s.VerifyAuditChain(t.Context(), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	return check
}

// wantIntact fails unless the chain verifies from its first row to its head.
func wantIntact(t testing.TB, s *Store) AuditChainCheck {
	t.Helper()
	check, rows := verified(t, s), storedAudit(t, s)
	if len(check.Breaks) != 0 || len(check.FailedAnchors) != 0 || !check.Done || check.Checked != int64(len(rows)) {
		t.Fatalf("verification of %d rows = %+v, want no break", len(rows), check)
	}
	return check
}

// A prune deletes the expired rows from the oldest on and appends the anchor
// that the first row left links to. The rows keep consecutive ids.
func TestAnAuditPruneLeavesAnAnchor(t *testing.T) {
	s := newAuditStore(t)
	const old = pruneBefore - 10
	appendAudit(t, s, auditAt(old, old+1, old+2, pruneNow)...)
	third := storedAudit(t, s)[2]
	if got := prune(t, s, 100); got != (auditlog.Pruned{Events: 3}) {
		t.Fatalf("prune = %+v, want 3 events and no more", got)
	}
	rows := storedAudit(t, s)
	if !slices.Equal(auditIDs(rows), []uint64{4, 5}) {
		t.Fatalf("ids left = %v, want 4 and the anchor 5", auditIDs(rows))
	}
	want := auditlog.Event{
		At: pruneNow, TenantID: 1, ActorKind: "system", ActorName: "retention",
		Action: "audit.trim", ObjectKind: "audit_event", ObjectID: "3", Result: "ok",
	}
	if got := rows[1].event(); got != want || !bytes.Equal(rows[1].AnchorHash, third.Hash) {
		t.Fatalf("anchor = %+v with hash %x, want %+v with row 3's %x", got, rows[1].AnchorHash, want, third.Hash)
	}
	check := wantIntact(t, s)
	if check.Start.ID != 4 || check.OldestAt != pruneNow || check.StartAnchorAt != pruneNow || check.StartAnchorAction != "audit.trim" || check.StartAnchorLeft != 2 {
		t.Errorf("verification after the prune = %+v", check)
	}
	if got := prune(t, s, 100); got != (auditlog.Pruned{}) {
		t.Errorf("a second prune = %+v, want nothing", got)
	}
	if n := len(storedAudit(t, s)); n != 2 {
		t.Errorf("a prune of nothing left %d rows, want no new anchor", n)
	}
}

// The last row of the chain is never deleted, even when it is expired. Once
// the anchor is behind it the next call may delete it.
func TestAnAuditPruneKeepsTheHead(t *testing.T) {
	s := newAuditStore(t)
	appendAudit(t, s, auditAt(1)...)
	if got := prune(t, s, 100); got != (auditlog.Pruned{}) {
		t.Fatalf("prune of the only row = %+v, want nothing", got)
	}
	appendAudit(t, s, auditAt(2, 3)...)
	if got := prune(t, s, 100); got != (auditlog.Pruned{Events: 2, More: true}) {
		t.Fatalf("prune = %+v, want 2 events and more", got)
	}
	if rows := storedAudit(t, s); !slices.Equal(auditIDs(rows), []uint64{3, 4}) {
		t.Fatalf("ids left = %v, want the old head 3 and the anchor 4", auditIDs(rows))
	}
	if got := prune(t, s, 100); got != (auditlog.Pruned{Events: 1}) {
		t.Fatalf("prune = %+v, want the old head and no more", got)
	}
	wantIntact(t, s)
	appendAudit(t, s, auditAt(pruneNow)...)
	if rows := storedAudit(t, s); !slices.Equal(auditIDs(rows), []uint64{4, 5, 6}) {
		t.Fatalf("ids = %v, want 4, 5, 6", auditIDs(rows))
	}
	wantIntact(t, s)
}

// One call deletes at most 200 rows, whatever it is asked for.
func TestAnAuditPruneIsBounded(t *testing.T) {
	s := newAuditStore(t)
	for range 2 {
		appendAudit(t, s, auditAt(slices.Repeat([]int64{5}, 150)...)...)
	}
	appendAudit(t, s, auditAt(pruneNow)...)
	if got := prune(t, s, 1_000_000); got != (auditlog.Pruned{Events: 200, More: true}) {
		t.Fatalf("first prune = %+v, want 200 events and more", got)
	}
	if got := prune(t, s, 1_000_000); got != (auditlog.Pruned{Events: 100}) {
		t.Fatalf("second prune = %+v, want the other 100", got)
	}
	wantIntact(t, s)
}

// A row a clock that ran ahead dated years later goes with the expired rows
// behind it, and stays without them. A row up to an hour ahead stops the
// prune like any other that is not expired.
func TestAnAuditPruneAndRowsDatedAhead(t *testing.T) {
	margin := auditlog.FutureMargin.Milliseconds()
	many := func(n int, at int64) []int64 { return slices.Repeat([]int64{at}, n) }
	for _, c := range []struct {
		name  string
		times []int64
		first uint64 // the oldest row left
	}{
		{"expired behind it", []int64{1, farAhead, 2, pruneNow}, 4},
		{"expired behind several", []int64{farAhead, farAhead, 2, pruneNow}, 4},
		{"nothing expired behind it", []int64{1, farAhead, pruneNow, 2, pruneNow}, 2},
		{"first and nothing expired behind it", []int64{farAhead, pruneNow}, 1},
		{"only the head is expired behind it", []int64{1, farAhead, 2}, 4},
		{"an hour ahead", []int64{1, pruneNow + margin, 2, pruneNow}, 2},
		{"just over an hour ahead", []int64{1, pruneNow + margin + 1, 2, pruneNow}, 4},
		{"450 of them, expired behind", append(many(450, farAhead), 2, pruneNow), 452},
		{"450 of them, nothing expired behind", append(many(450, farAhead), pruneNow), 1},
		{"not expired before an expired one", []int64{1, pruneBefore, 2, pruneNow}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newAuditStore(t)
			for batch := range slices.Chunk(auditAt(c.times...), auditlog.MaxBatch) {
				appendAudit(t, s, batch...)
			}
			deleted, more := 0, true
			for calls := 0; more; calls++ {
				if calls == 10 {
					t.Fatal("the prune does not end")
				}
				got := prune(t, s, auditlog.MaxBatch)
				deleted, more = deleted+got.Events, got.More
			}
			rows := storedAudit(t, s)
			if rows[0].ID != c.first || deleted != int(c.first-1) {
				t.Fatalf("deleted %d, oldest left %d; want everything before %d", deleted, rows[0].ID, c.first)
			}
			wantIntact(t, s)
		})
	}
}

// A batch that does not link is deleted all the same, and its anchor says so.
// The rows left verify; the anchor is reported.
func TestAnAuditPruneOfABrokenBatchLeavesAFailedAnchor(t *testing.T) {
	for name, damage := range map[string]string{
		"a changed row":   "UPDATE audit_events SET actor_name = 'mallory' WHERE id = 2",
		"a deleted row":   "DELETE FROM audit_events WHERE id = 2",
		"a deleted first": "DELETE FROM audit_events WHERE id = 1",
		"a changed last":  "UPDATE audit_events SET object_id = '9' WHERE id = 3",
		"a changed link":  "UPDATE audit_events SET prev_hash = zeroblob(32) WHERE id = 3",
	} {
		t.Run(name, func(t *testing.T) {
			s := newAuditStore(t)
			appendAudit(t, s, auditAt(1, 2, 3, pruneNow)...)
			if err := s.DB().Exec(damage).Error; err != nil {
				t.Fatal(err)
			}
			prune(t, s, 100)
			rows := storedAudit(t, s)
			if len(rows) != 2 || rows[0].ID != 4 {
				t.Fatalf("ids left = %v, want 4 and the anchor", auditIDs(rows))
			}
			if got := rows[1].event(); got.Result != auditlog.ResultFailed || got.Code != messages.ErrorAuditChainBroken || got.ObjectID != "3" {
				t.Fatalf("anchor = %+v, want failed with %s", got, messages.ErrorAuditChainBroken)
			}
			check := verified(t, s)
			if len(check.Breaks) != 0 || !slices.Equal(check.FailedAnchors, []uint64{5}) || !check.Done {
				t.Fatalf("verification = %+v, want only the failed anchor 5", check)
			}
		})
	}
}

// Another prune that deletes rows after this one chose them: what is left of
// the choice is deleted and links to the other's anchor, and when nothing is
// left, the answer says that there may be more.
func TestAnAuditPruneBesideAnother(t *testing.T) {
	for _, c := range []struct {
		other int // how many rows the other prune deletes
		want  auditlog.Pruned
		left  []uint64
	}{
		{2, auditlog.Pruned{Events: 1}, []uint64{4, 5, 6}},
		{3, auditlog.Pruned{More: true}, []uint64{4, 5}},
	} {
		t.Run(fmt.Sprint(c.other), func(t *testing.T) {
			s := openAuditStore(t, filepath.Join(t.TempDir(), "gpuworks.db"))
			appendAudit(t, s, auditAt(1, 2, 3, pruneNow)...)
			reads := 0
			if err := s.readDB.Callback().Query().After("gorm:query").Register("test:prune", func(*gorm.DB) {
				if reads++; reads == 3 { // the last of the reads that choose
					prune(t, s, c.other)
				}
			}); err != nil {
				t.Fatal(err)
			}
			if got := prune(t, s, 100); got != c.want {
				t.Errorf("prune = %+v, want %+v", got, c.want)
			}
			if rows := storedAudit(t, s); !slices.Equal(auditIDs(rows), c.left) {
				t.Errorf("ids left = %v, want %v", auditIDs(rows), c.left)
			}
			wantIntact(t, s)
		})
	}
}

// The reads of a prune and of a verification go by primary key, or to one
// object through its index, without a sort or a walk of the table.
func TestAuditPruneAndVerificationPlans(t *testing.T) {
	s := newAuditStore(t)
	appendAudit(t, s, auditAt(1, 2, 3, farAhead, 4, pruneNow, pruneNow)...)
	prune(t, s, 2)
	const (
		byID   = "SEARCH audit_events USING INTEGER PRIMARY KEY (rowid"
		ends   = "SCAN audit_events" // the first or last row: a LIMIT 1 in key order
		anchor = "SEARCH audit_events USING INDEX idx_audit_events_tenant_object_at (tenant_id=? AND object_kind=? AND object_id=?)"
	)
	for _, c := range []struct {
		name string
		run  func()
		want []string
	}{
		// The head, the oldest rows, the row after them; then in the write
		// the rows, the anchor before them and the head for the insert.
		{"prune", func() { prune(t, s, 2) }, []string{ends, byID, byID, byID, anchor, ends}},
		// The oldest row, the anchor before it, the page.
		{"verification", func() { verified(t, s) }, []string{ends, anchor, byID}},
	} {
		sent := auditStatements(t, s.DB(), c.run)
		if len(sent) != len(c.want) {
			t.Fatalf("%s: %d reads, want %d: %+v", c.name, len(sent), len(c.want), sent)
		}
		for i, st := range sent {
			plan := queryPlan(t, s.DB(), st.sql, st.vars)
			if plan != c.want[i] && !(c.want[i] == byID && strings.HasPrefix(plan, byID)) {
				t.Errorf("%s, read %d: plan %q, want %q\n  sql %s", c.name, i, plan, c.want[i], st.sql)
			}
			if c.want[i] == ends && !strings.HasSuffix(st.sql, " LIMIT 1") {
				t.Errorf("%s, read %d is not limited to one row: %s %v", c.name, i, st.sql, st.vars)
			}
		}
	}
}
