package store

import (
	"bytes"
	"context"
	"path/filepath"
	"slices"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func damage(t testing.TB, s *Store, statements ...string) {
	t.Helper()
	for _, sql := range statements {
		if err := s.DB().Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func shortAuditPages(t *testing.T, rows int) {
	t.Helper()
	was := auditVerifyPage
	auditVerifyPage = rows
	t.Cleanup(func() { auditVerifyPage = was })
}

// Every change made without computing the chain again is found at its row, and
// the check goes on behind it: two breaks are both listed.
func TestAuditVerificationFindsEachBreak(t *testing.T) {
	for _, c := range []struct {
		name   string
		damage []string
		want   []uint64
	}{
		{"nothing changed", nil, nil},
		{"a changed row", []string{"UPDATE audit_events SET actor_name = 'mallory' WHERE id = 3"}, []uint64{3}},
		{"a changed row with a made up hash", []string{"UPDATE audit_events SET actor_name = 'mallory', hash = zeroblob(32) WHERE id = 3"}, []uint64{3, 4}},
		{"a deleted row", []string{"DELETE FROM audit_events WHERE id = 3"}, []uint64{4}},
		{"two swapped rows", []string{
			"UPDATE audit_events SET id = 100 WHERE id = 3", "UPDATE audit_events SET id = 3 WHERE id = 4", "UPDATE audit_events SET id = 4 WHERE id = 100",
		}, []uint64{3, 4, 5}},
		{"a row moved to another tenant", []string{"UPDATE audit_events SET tenant_id = 9 WHERE id = 5"}, []uint64{5}},
		{"another encoding version", []string{"UPDATE audit_events SET hash_version = 2 WHERE id = 6"}, []uint64{6}},
		{"the first row's link", []string{"UPDATE audit_events SET prev_hash = hash WHERE id = 1"}, []uint64{1}},
		{"the first row deleted", []string{"DELETE FROM audit_events WHERE id = 1"}, []uint64{2}},
		{"two separate changes", []string{"UPDATE audit_events SET object_id = 'x' WHERE id = 2", "DELETE FROM audit_events WHERE id = 6"}, []uint64{2, 7}},
	} {
		for _, rows := range []int{500, 2} {
			t.Run(c.name, func(t *testing.T) {
				shortAuditPages(t, rows)
				s := newAuditStore(t)
				appendAudit(t, s, auditEventsAcross(8, 2)...)
				damage(t, s, c.damage...)
				check := verified(t, s)
				left := storedAudit(t, s)
				if !slices.Equal(check.Breaks, c.want) {
					t.Errorf("pages of %d: breaks %v, want %v", rows, check.Breaks, c.want)
				}
				if check.Checked != int64(len(left)) || !check.Done || check.Start.ID != left[0].ID || check.Last.ID != 8 || !bytes.Equal(check.Last.Hash, left[len(left)-1].Hash) {
					t.Errorf("pages of %d: check = %+v, want all %d rows to the head", rows, check, len(left))
				}
			})
		}
	}
}

func TestAuditVerificationOfAnEmptyTable(t *testing.T) {
	s := newAuditStore(t)
	check := verified(t, s)
	if !check.Done || check.Checked != 0 || check.Start != nil || check.Last != nil || len(check.Breaks) != 0 {
		t.Fatalf("check of an empty table = %+v", check)
	}
	// A prune never empties the table, so a place in an empty one is a break.
	check, err := s.VerifyAuditChain(t.Context(), &AuditChainLink{ID: 4, Hash: make([]byte, 32)}, 0)
	if err != nil || !slices.Equal(check.Breaks, []uint64{4}) || !check.Done {
		t.Fatalf("check behind row 4 of an empty table = %+v, %v", check, err)
	}
}

// Calls that each go on from the last one check every row once and find what
// one call finds.
func TestAuditVerificationResumes(t *testing.T) {
	s := newAuditStore(t)
	appendAudit(t, s, auditEventsAcross(10, 2)...)
	damage(t, s, "UPDATE audit_events SET object_id = 'x' WHERE id IN (3, 7)")
	var at *AuditChainLink
	var checked int64
	var breaks []uint64
	for calls := 1; ; calls++ {
		check, err := s.VerifyAuditChain(t.Context(), at, 3)
		if err != nil {
			t.Fatal(err)
		}
		if check.Checked > 3 {
			t.Fatalf("one call checked %d rows, the limit is 3", check.Checked)
		}
		at, checked, breaks = check.Last, checked+check.Checked, append(breaks, check.Breaks...)
		if check.Done {
			break
		}
		if calls == 10 {
			t.Fatal("the verification does not end")
		}
	}
	if checked != 10 || !slices.Equal(breaks, []uint64{3, 7}) || at.ID != 10 {
		t.Fatalf("checked %d rows, breaks %v, ended at %d", checked, breaks, at.ID)
	}

	// The row gone on from is read again.
	rows := storedAudit(t, s)
	fifth := rows[4].link()
	for name, c := range map[string]struct {
		after  AuditChainLink
		damage string
		want   []uint64
	}{
		"unchanged":         {fifth, "", []uint64{7}},
		"a made up place":   {AuditChainLink{ID: 5, Hash: make([]byte, 32)}, "", []uint64{5, 7}},
		"behind the head":   {AuditChainLink{ID: 11, Hash: make([]byte, 32)}, "", []uint64{11}},
		"changed meanwhile": {fifth, "UPDATE audit_events SET hash = zeroblob(32) WHERE id = 5", []uint64{5, 6, 7}},
		"deleted meanwhile": {fifth, "DELETE FROM audit_events WHERE id = 5", []uint64{5, 7}},
	} {
		undone := s.db.Transaction(func(tx *gorm.DB) error {
			if c.damage != "" {
				if err := tx.Exec(c.damage).Error; err != nil {
					t.Fatal(err)
				}
			}
			inside := &Store{db: tx, readDB: tx, storeState: s.storeState}
			check, err := inside.VerifyAuditChain(t.Context(), &c.after, 0)
			if err != nil || !slices.Equal(check.Breaks, c.want) || !check.Done {
				t.Errorf("%s: %+v, %v; want breaks %v", name, check, err, c.want)
			}
			return context.Canceled
		})
		if undone == nil {
			t.Fatal("the damage was committed")
		}
	}
}

// A call stops at 1000 breaks, in the middle of a page if need be, and the next
// goes on behind them.
func TestAuditVerificationReportsBreaksInParts(t *testing.T) {
	shortAuditPages(t, 300)
	s := newAuditStore(t)
	for range 6 {
		appendAudit(t, s, auditEventsAcross(auditlog.MaxBatch, 1)...)
	}
	damage(t, s, "UPDATE audit_events SET actor_name = 'mallory'")
	first := verified(t, s)
	if len(first.Breaks) != 1000 || first.Done || first.Last.ID != 1000 || first.Checked != 1000 {
		t.Fatalf("first call: %d breaks, done %v, ended at %d after %d rows", len(first.Breaks), first.Done, first.Last.ID, first.Checked)
	}
	second, err := s.VerifyAuditChain(t.Context(), first.Last, 0)
	if err != nil || len(second.Breaks) != 200 || second.Breaks[0] != 1001 || !second.Done {
		t.Fatalf("second call: %d breaks, done %v, %v", len(second.Breaks), second.Done, err)
	}
}

// A prune between two calls: the check goes on from the anchor and says how
// many rows were deleted unchecked. When only checked rows were deleted, the
// anchor must hold the hash that was checked.
func TestAuditVerificationGoesOnBehindAPrune(t *testing.T) {
	const old = pruneBefore - 10
	for _, c := range []struct {
		name      string
		checked   int
		damage    string
		unchecked int64
		breaks    []uint64
	}{
		{"past the place", 2, "", 3, nil},
		{"up to the place", 5, "", 0, nil},
		{"before the place", 6, "", 0, nil},
		{"up to the place, with a forged anchor", 5, "UPDATE audit_events SET anchor_hash = zeroblob(32) WHERE id = 9", 0, []uint64{6, 9}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newAuditStore(t)
			appendAudit(t, s, auditAt(old, old, old, old, old, pruneNow, pruneNow, pruneNow)...)
			first, err := s.VerifyAuditChain(t.Context(), nil, c.checked)
			if err != nil || first.Last.ID != uint64(c.checked) {
				t.Fatalf("first call = %+v, %v", first, err)
			}
			prune(t, s, 100)
			if c.damage != "" {
				damage(t, s, c.damage)
			}
			check, err := s.VerifyAuditChain(t.Context(), first.Last, 0)
			if err != nil || check.TrimmedUnverified != c.unchecked || !slices.Equal(check.Breaks, c.breaks) || !check.Done || check.Last.ID != 9 {
				t.Fatalf("check behind the prune = %+v, %v; want %d unchecked, breaks %v", check, err, c.unchecked, c.breaks)
			}
		})
	}
}

// Rows computed again behind a prune, with an anchor to match, link to each
// other. A check that goes on from the last row deleted still knows its hash.
func TestAuditVerificationRemembersTheHashAPruneDeleted(t *testing.T) {
	s := newAuditStore(t)
	appendAudit(t, s, auditAt(1, 2, pruneNow, pruneNow)...)
	first, err := s.VerifyAuditChain(t.Context(), nil, 2)
	if err != nil || first.Last.ID != 2 {
		t.Fatalf("first call = %+v, %v", first, err)
	}
	prune(t, s, 100)
	forged := bytes.Repeat([]byte{7}, 32)
	prev := forged
	for _, row := range storedAudit(t, s) {
		if row.AnchorHash != nil {
			row.AnchorHash = forged
		}
		row.PrevHash = prev
		if prev, err = auditRowHash(&row); err != nil {
			t.Fatal(err)
		}
		if err := s.DB().Exec("UPDATE audit_events SET prev_hash = ?, hash = ?, anchor_hash = ? WHERE id = ?", row.PrevHash, prev, row.AnchorHash, row.ID).Error; err != nil {
			t.Fatal(err)
		}
	}
	wantIntact(t, s)
	check, err := s.VerifyAuditChain(t.Context(), first.Last, 0)
	if err != nil || !slices.Equal(check.Breaks, []uint64{3}) || !check.Done {
		t.Fatalf("check behind the prune = %+v, %v; want a break at 3", check, err)
	}
}

// A prune while a page is being read, on a database file, where the reads
// have a pool of their own: the page is of one moment, and the next one goes
// on behind the prune.
func TestAPruneDuringAnAuditVerification(t *testing.T) {
	shortAuditPages(t, 2)
	s := openAuditStore(t, filepath.Join(t.TempDir(), "gpuworks.db"))
	const old = pruneBefore - 10
	appendAudit(t, s, auditAt(old, old, old, old, old, pruneNow, pruneNow)...)
	reads := 0
	if err := s.readDB.Callback().Query().After("gorm:query").Register("test:prune", func(*gorm.DB) {
		// After the oldest row of the first page is read; id 1 has no anchor
		// to look up.
		if reads++; reads == 1 {
			if got := prune(t, s, 100); got.Events != 5 {
				t.Errorf("the prune beside the read = %+v, want 5 events", got)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	check := verified(t, s)
	if len(check.Breaks) != 0 || check.Start.ID != 1 || check.Checked != 2+3 || check.TrimmedUnverified != 3 || !check.Done || check.Last.ID != 8 {
		t.Fatalf("check = %+v; want rows 1 and 2, 3 rows pruned unchecked, then 6 to 8", check)
	}
}

// What a first read shows and a second does not is not reported.
func TestABreakIsReportedOnlyWhenReadTwice(t *testing.T) {
	s := newAuditStore(t)
	appendAudit(t, s, auditEventsAcross(4, 1)...)
	garbled := 0
	if err := s.DB().Callback().Query().After("gorm:query").Register("test:garble", func(tx *gorm.DB) {
		if rows, ok := tx.Statement.Dest.(*[]auditRowRead); ok && len(*rows) == 4 && garbled == 0 {
			garbled++
			(*rows)[2].ActorName = "garbled"
		}
	}); err != nil {
		t.Fatal(err)
	}
	if check := verified(t, s); garbled != 1 || len(check.Breaks) != 0 || check.Checked != 4 {
		t.Fatalf("check after %d garbled read = %+v, want no break and each row counted once", garbled, check)
	}
}

// After a prune the first row must link to its anchor: without the anchor, or
// with another hash in it, that is a break.
func TestAuditVerificationNeedsTheStartAnchor(t *testing.T) {
	for name, c := range map[string]struct {
		damage string
		want   []uint64
	}{
		"intact":         {"", nil},
		"missing":        {"DELETE FROM audit_events WHERE id = 5", []uint64{3, 6}},
		"another hash":   {"UPDATE audit_events SET anchor_hash = zeroblob(32) WHERE id = 5", []uint64{3, 5}},
		"another object": {"UPDATE audit_events SET object_id = '1' WHERE id = 5", []uint64{3, 5}},
		"the row behind": {"DELETE FROM audit_events WHERE id = 3", []uint64{4}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newAuditStore(t)
			appendAudit(t, s, auditAt(1, 2, pruneNow, pruneNow)...)
			prune(t, s, 100)
			appendAudit(t, s, auditAt(pruneNow)...)
			if c.damage != "" {
				damage(t, s, c.damage)
			}
			if check := verified(t, s); !slices.Equal(check.Breaks, c.want) {
				t.Errorf("breaks %v, want %v", check.Breaks, c.want)
			}
		})
	}
}

// Without audit events, or with a storage that has no chain, the check says
// so instead of reporting an intact chain.
func TestAuditVerificationNeedsAChain(t *testing.T) {
	off := newTestStore(t)
	defer off.Close()
	if check, err := off.VerifyAuditChain(t.Context(), nil, 0); refusalCode(err) != messages.ErrorAuditNotEnabled || check.Done {
		t.Errorf("without audit events = %+v, %v; want %s", check, err, messages.ErrorAuditNotEnabled)
	}
	other := &Store{storeState: &storeState{audit: &auditState{storage: fixtureStorage{}}}}
	check, err := other.VerifyAuditChain(t.Context(), nil, 0)
	if refusalCode(err) != messages.ErrorAuditStorageUnsupported || check.Done {
		t.Errorf("without a chain = %+v, %v; want %s", check, err, messages.ErrorAuditStorageUnsupported)
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	on := newAuditStore(t)
	appendAudit(t, on, auditEventsAcross(1, 1)...)
	if check, err := on.VerifyAuditChain(ended, nil, 0); err == nil || check.Done {
		t.Errorf("on an ended context = %+v, %v; want an error", check, err)
	}
}
