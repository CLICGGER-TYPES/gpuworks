package store

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
)

var updateAuditGolden = flag.Bool("update-audit-golden", false, "write testdata/audit_encoding_v1.golden, for a new encoding version only")

// auditTestTime is when the events of these tests happened.
const auditTestTime = 1_766_534_400_000

// auditEventAt is an event of tenant about the object id.
func auditEventAt(tenant uint, id string, at int64) auditlog.Event {
	return auditlog.Event{
		At: at, TenantID: tenant, ActorKind: auditlog.ActorSession, ActorUserID: 1, ActorName: "kim",
		Action: "deployments.delete", ObjectKind: "deployment", ObjectID: id, Result: auditlog.ResultOK,
	}
}

// auditEventsAcross is n events dealt in turn to tenants 1 to tenants.
func auditEventsAcross(n, tenants int) []auditlog.Event {
	events := make([]auditlog.Event, n)
	for i := range events {
		events[i] = auditEventAt(uint(i%tenants+1), fmt.Sprint(i), auditTestTime+int64(i))
	}
	return events
}

// appendAudit appends events in one transaction.
func appendAudit(t testing.TB, s *Store, events ...auditlog.Event) {
	t.Helper()
	if err := s.db.Transaction(func(tx *gorm.DB) error { return s.appendAuditRows(tx, events) }); err != nil {
		t.Fatal(err)
	}
}

// storedAudit is the whole table in the order of the chain.
func storedAudit(t testing.TB, s *Store) []AuditEvent {
	t.Helper()
	var rows []AuditEvent
	if err := s.DB().Order("id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

// wantOneChain fails unless the stored rows are n links from the first on.
func wantOneChain(t testing.TB, s *Store, n int) []AuditEvent {
	t.Helper()
	rows := storedAudit(t, s)
	if len(rows) != n {
		t.Fatalf("%d audit events stored, want %d", len(rows), n)
	}
	at := auditChainStart()
	for i := range rows {
		if !at.follows(&rows[i]) {
			t.Fatalf("row %d does not follow row %d", rows[i].ID, at.ID)
		}
		at = rows[i].link()
	}
	return rows
}

// auditGoldenRows are the rows the golden file pins: one with every ordinary
// column, one with the retention days, and one that marks a prune.
func auditGoldenRows() map[string]*AuditEvent {
	prev := bytes.Repeat([]byte{0xab}, 32)
	return map[string]*AuditEvent{
		"plain": {
			ID: 42, At: 1_796_000_000_123, TenantID: 3,
			ActorKind: "session", ActorUserID: ptr(uint(7)), ActorName: "zoë", OnBehalfOf: ptr("mcp"),
			Action: "deployments.delete", ObjectKind: ptr("deployment"), ObjectID: ptr("12"), ObjectName: ptr("qwen-7b"),
			Result: "refused", Code: ptr("ACTION_NOT_ALLOWED"),
			RequestID: ptr("r1a2b3c4d-17"), ClientAddr: ptr("203.0.113.9"), PeerAddr: ptr("192.0.2.1"), CredentialRef: ptr("ref-1"),
			HashVersion: 1, PrevHash: prev,
		},
		"retention_set": {
			ID: 43, At: 1_796_000_000_124, TenantID: 1,
			ActorKind: "session", ActorUserID: ptr(uint(1)), ActorName: "admin",
			Action: "audit.retention_set", Result: "ok", RetentionDaysBefore: ptr(180), RetentionDaysAfter: ptr(30),
			HashVersion: 1, PrevHash: prev,
		},
		"anchor": {
			ID: 44, At: 1_796_000_000_125, TenantID: 1, ActorKind: "system", ActorName: "retention",
			Action: "audit.trim", ObjectKind: ptr("audit_event"), ObjectID: ptr("41"), Result: "ok",
			AnchorHash:  bytes.Repeat([]byte{0xcd}, 32),
			HashVersion: 1, PrevHash: prev,
		},
	}
}

// Version 1 of the encoding is published, and verifiers outside this
// repository are written against it, so its bytes never change:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run TestAuditEncodingV1IsPinned ./internal/server/store/
func TestAuditEncodingV1IsPinned(t *testing.T) {
	var got strings.Builder
	rows := auditGoldenRows()
	for _, name := range []string{"plain", "retention_set", "anchor"} {
		sum, err := auditRowHash(rows[name])
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&got, "%s\nencoding %s\nhash %s\n", name, hex.EncodeToString(auditEncodingV1(rows[name])), hex.EncodeToString(sum))
	}
	path := filepath.Join("testdata", "audit_encoding_v1.golden")
	if *updateAuditGolden {
		if err := os.WriteFile(path, []byte(got.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != string(want) {
		t.Fatalf("encoding version 1 changed:\n got %s\nwant %s", got.String(), want)
	}
}

// The encoding of the anchor written out by hand from the published rules, so
// that the golden file is not only what the code once gave.
func TestAuditEncodingV1FollowsThePublishedRules(t *testing.T) {
	int8b := func(v byte) string { return strings.Repeat("\x00", 7) + string([]byte{v}) }
	text := func(s string) string { return "\x00\x00\x00" + string([]byte{byte(len(s))}) + s }
	row := auditGoldenRows()["anchor"]
	row.At = 9
	want := "\x01" + int8b(44) + int8b(9) + int8b(1) + // version, id, at, tenant_id
		text("system") + "\x00" + text("retention") + "\x00" + // actor_kind, actor_user_id, actor_name, on_behalf_of
		text("audit.trim") + "\x01" + text("audit_event") + "\x01" + text("41") + "\x00" + // action, object_kind, object_id, object_name
		text("ok") + "\x00" + "\x00\x00" + // result, code, retention_days_before, retention_days_after
		"\x00\x00\x00\x00" + // request_id, client_addr, peer_addr, credential_ref
		"\x01" + strings.Repeat("\xcd", 32) // anchor_hash
	if got := auditEncodingV1(row); string(got) != want {
		t.Fatalf("encoding\n %x, want\n %x", got, want)
	}
	// A change of any column changes the encoding, NULL and empty differ.
	base := auditGoldenRows()["plain"]
	seen := map[string]string{string(auditEncodingV1(base)): "unchanged"}
	for name, change := range map[string]func(*AuditEvent){
		"id": func(r *AuditEvent) { r.ID++ }, "at": func(r *AuditEvent) { r.At++ }, "tenant_id": func(r *AuditEvent) { r.TenantID++ },
		"actor_kind": func(r *AuditEvent) { r.ActorKind = "api_key" }, "actor_user_id": func(r *AuditEvent) { r.ActorUserID = nil },
		"actor_name": func(r *AuditEvent) { r.ActorName = "" }, "on_behalf_of": func(r *AuditEvent) { r.OnBehalfOf = nil },
		"on_behalf_of empty": func(r *AuditEvent) { r.OnBehalfOf = ptr("") }, "action": func(r *AuditEvent) { r.Action = "nodes.delete" },
		"object_kind": func(r *AuditEvent) { r.ObjectKind = nil }, "object_id": func(r *AuditEvent) { r.ObjectID = nil },
		"object_name": func(r *AuditEvent) { r.ObjectName = nil }, "result": func(r *AuditEvent) { r.Result = "failed" },
		"code": func(r *AuditEvent) { r.Code = nil }, "retention_days_before": func(r *AuditEvent) { r.RetentionDaysBefore = ptr(0) },
		"retention_days_after": func(r *AuditEvent) { r.RetentionDaysAfter = ptr(0) }, "request_id": func(r *AuditEvent) { r.RequestID = nil },
		"client_addr": func(r *AuditEvent) { r.ClientAddr = nil }, "peer_addr": func(r *AuditEvent) { r.PeerAddr = nil },
		"credential_ref": func(r *AuditEvent) { r.CredentialRef = nil }, "anchor_hash": func(r *AuditEvent) { r.AnchorHash = make([]byte, 32) },
	} {
		row := *base
		change(&row)
		enc := string(auditEncodingV1(&row))
		if same, ok := seen[enc]; ok {
			t.Errorf("a changed %s encodes like %s", name, same)
		}
		seen[enc] = name
	}
}

func TestAuditRowFollowsOnlyItsUnchangedPredecessor(t *testing.T) {
	good := auditGoldenRows()["plain"]
	sum, err := auditRowHash(good)
	if err != nil {
		t.Fatal(err)
	}
	good.Hash = sum
	before := AuditChainLink{ID: good.ID - 1, Hash: good.PrevHash}
	if !before.follows(good) {
		t.Fatal("an unchanged row does not follow the one before it")
	}
	if (AuditChainLink{ID: good.ID - 2, Hash: good.PrevHash}).follows(good) {
		t.Error("a row follows one two ids before it")
	}
	if (AuditChainLink{ID: good.ID - 1, Hash: sum}).follows(good) {
		t.Error("a row follows another hash than its prev_hash")
	}
	changed := *good
	changed.ActorName = "mallory"
	if before.follows(&changed) {
		t.Error("a changed row follows")
	}
	unknown := *good
	unknown.HashVersion = 2
	if _, err := auditRowHash(&unknown); !errors.Is(err, errAuditHashVersion) {
		t.Errorf("hash of an unknown version = %v, want errAuditHashVersion", err)
	}
	if before.follows(&unknown) {
		t.Error("a row of an unknown encoding follows")
	}
}

// A rolled back write leaves nothing: the next append takes the same id after
// the same head.
func TestARolledBackAuditAppendLeavesNoLink(t *testing.T) {
	s := newAuditStore(t)
	appendAudit(t, s, auditEventsAcross(2, 1)...)
	undone := errors.New("the write failed after its event")
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := s.appendAuditRows(tx, auditEventsAcross(1, 1)); err != nil {
			return err
		}
		return undone
	}); !errors.Is(err, undone) {
		t.Fatal(err)
	}
	wantOneChain(t, s, 2)
	appendAudit(t, s, auditEventAt(1, "after", auditTestTime))
	if rows := wantOneChain(t, s, 3); *rows[2].ObjectID != "after" {
		t.Fatalf("row 3 is about %s", *rows[2].ObjectID)
	}
}

// Several appends in one transaction each follow the one before.
func TestAuditAppendsOfOneTransactionFollowEachOther(t *testing.T) {
	s := newAuditStore(t)
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		return errors.Join(s.appendAuditRows(tx, auditEventsAcross(3, 2)), s.appendAuditRows(tx, auditEventsAcross(2, 1)))
	}); err != nil {
		t.Fatal(err)
	}
	wantOneChain(t, s, 5)
}

// Eight writers at once, on a database file and with batches over several
// tenants, make one chain without a gap.
func TestConcurrentAuditAppendsMakeOneChain(t *testing.T) {
	s := openAuditStore(t, filepath.Join(t.TempDir(), "gpuworks.db"))
	const writers, appends = 8, 20
	errs := make(chan error, writers)
	total := 0
	for w := range writers {
		for i := range appends {
			total += 1 + (w+i)%3
		}
		go func() {
			var err error
			for i := range appends {
				err = errors.Join(err, s.db.Transaction(func(tx *gorm.DB) error {
					return s.appendAuditRows(tx, auditEventsAcross(1+(w+i)%3, 3))
				}))
			}
			errs <- err
		}()
	}
	for range writers {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	wantOneChain(t, s, total)
}

// countStatements counts the statements s runs, by GORM's operation.
func countStatements(t testing.TB, s *Store) map[string]int {
	t.Helper()
	counts := map[string]int{}
	cb := s.DB().Callback()
	count := func(kind string) func(*gorm.DB) { return func(*gorm.DB) { counts[kind]++ } }
	for _, err := range []error{
		cb.Query().After("gorm:query").Register("test:count", count("query")),
		cb.Create().After("gorm:create").Register("test:count", count("create")),
		cb.Update().After("gorm:update").Register("test:count", count("update")),
		cb.Delete().After("gorm:delete").Register("test:count", count("delete")),
		cb.Row().After("gorm:row").Register("test:count", count("row")),
		cb.Raw().After("gorm:raw").Register("test:count", count("raw")),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	return counts
}

// An append reads the head once, whatever it appends, and inserts each
// tenant's rows 50 to a statement. The rows keep the order of the events.
func TestAnAuditAppendReadsTheHeadOnceAndInsertsInBatches(t *testing.T) {
	s := newAuditStore(t)
	counts := countStatements(t, s)
	stored := 0
	for _, c := range []struct{ events, tenants, inserts int }{
		{1, 1, 1}, {50, 1, 1}, {51, 1, 2}, {200, 1, 4}, {2, 2, 2}, {100, 2, 2}, {103, 2, 4}, {200, 20, 20},
	} {
		events := auditEventsAcross(c.events, c.tenants)
		clear(counts)
		appendAudit(t, s, events...)
		if counts["query"] != 1 || counts["create"] != c.inserts || len(counts) != 2 {
			t.Errorf("%d events of %d tenants ran %v, want 1 query and %d creates", c.events, c.tenants, counts, c.inserts)
		}
		rows := wantOneChain(t, s, stored+c.events)[stored:]
		for i := range rows {
			if got := rows[i].event(); got != events[i] {
				t.Fatalf("event %d of %d came back as %+v, want %+v", i, c.events, got, events[i])
			}
		}
		stored += c.events
	}
}

// What is absent is NULL in the table, never an empty text.
func TestAnAbsentAuditFactIsNull(t *testing.T) {
	s := newAuditStore(t)
	appendAudit(t, s, auditlog.Event{At: 1, TenantID: 1, ActorKind: auditlog.ActorSystem, ActorName: "seed", Action: "users.create", Result: auditlog.ResultOK})
	var absent int
	if err := s.DB().Raw(`SELECT count(*) FROM audit_events WHERE actor_user_id IS NULL AND on_behalf_of IS NULL AND object_kind IS NULL
		AND object_id IS NULL AND object_name IS NULL AND code IS NULL AND retention_days_before IS NULL AND retention_days_after IS NULL
		AND request_id IS NULL AND client_addr IS NULL AND peer_addr IS NULL AND credential_ref IS NULL AND anchor_hash IS NULL`).Scan(&absent).Error; err != nil || absent != 1 {
		t.Fatalf("rows with every absent fact NULL = %d, %v; want 1", absent, err)
	}
}

// Appending the largest batch holds the writer for less than the 100 ms a
// write transaction may take (docs/dev/batch-operations.md).
//
//	GPUWORKS_TEST_PERF=1 go test -tags tenantguard -count=1 -v -run '^TestAnAuditAppendHoldsTheWriterBriefly$' ./internal/server/store/
func TestAnAuditAppendHoldsTheWriterBriefly(t *testing.T) {
	if os.Getenv("GPUWORKS_TEST_PERF") != "1" {
		t.Skip("write-lock hold on a database file; set GPUWORKS_TEST_PERF=1 on an idle host to run (full command in the test's doc comment)")
	}
	const target = 100 * time.Millisecond
	s := openAuditStore(t, filepath.Join(t.TempDir(), "gpuworks.db"))
	for range 50 {
		appendAudit(t, s, auditEventsAcross(auditlog.MaxBatch, 1)...)
	}
	for _, tenants := range []int{1, 20} {
		var held []time.Duration
		for range 5 {
			events := auditEventsAcross(auditlog.MaxBatch, tenants)
			began := time.Now()
			appendAudit(t, s, events...)
			held = append(held, time.Since(began))
		}
		slices.Sort(held)
		t.Logf("%d events of %d tenants held the writer %v", auditlog.MaxBatch, tenants, held)
		if !raceDetectorEnabled && held[len(held)/2] > target {
			t.Errorf("%d events of %d tenants: median %v, over the %v target", auditlog.MaxBatch, tenants, held[len(held)/2], target)
		}
	}
}

// The main database takes the events of a write in the write's own
// transaction, and a store that keeps none, or one inside another's
// transaction, hands out no storage.
func TestTheMainAuditStorageWritesInTheBusinessTransaction(t *testing.T) {
	s := newAuditStore(t)
	storage, err := s.auditStorage()
	if err != nil {
		t.Fatal(err)
	}
	main, ok := storage.(transactionalAudit)
	if !ok || !storage.Capabilities().Transactional {
		t.Fatalf("the main database's storage is a %T with %+v", storage, storage.Capabilities())
	}
	undone := errors.New("undone")
	for _, result := range []error{undone, nil} {
		if err := s.db.Transaction(func(tx *gorm.DB) error {
			if err := main.appendAuditTx(t.Context(), tx, auditEventsAcross(1, 1), time.Time{}); err != nil {
				return err
			}
			return result
		}); !errors.Is(err, result) {
			t.Fatal(err)
		}
	}
	wantOneChain(t, s, 1)
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.db.Transaction(func(tx *gorm.DB) error { return main.appendAuditTx(ended, tx, auditEventsAcross(1, 1), time.Time{}) }); err == nil {
		t.Error("an append on an ended context succeeded")
	}

	other := fixtureStorage{}
	if got, err := (&Store{storeState: &storeState{audit: &auditState{storage: other}}}).auditStorage(); err != nil || got != auditlog.Storage(other) {
		t.Errorf("a store with another storage answers %T, %v", got, err)
	}
	bound := &Store{storeState: &storeState{audit: s.audit.bound()}}
	if got, err := bound.auditStorage(); err == nil {
		t.Errorf("a store inside another's transaction hands out %T", got)
	}
	off := newTestStore(t)
	defer off.Close()
	if got, err := off.auditStorage(); err == nil {
		t.Errorf("a store without audit events hands out %T", got)
	}
}

// Another process may hold the write lock of the file, such as a maintenance
// command. An append and a prune wait for it like every other write, and
// follow what that process committed meanwhile. SQLite refuses the lock at once
// to a transaction that has read before it.
func TestAuditWritesWaitForAnotherProcess(t *testing.T) {
	for name, write := range map[string]func(mainAuditStorage) error{
		"append": func(m mainAuditStorage) error { return m.Append(t.Context(), auditEventsAcross(1, 1)) },
		"prune": func(m mainAuditStorage) error {
			pruned, err := m.Prune(t.Context(), auditTestTime+1, auditTestTime+1, 1)
			if err == nil && pruned.Events != 1 {
				return fmt.Errorf("pruned %+v, want 1 event", pruned)
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "gpuworks.db")
			s, other := openAuditStore(t, path), openAuditStore(t, path)
			appendAudit(t, s, auditEventsAcross(2, 1)...)
			held := other.db.Begin()
			if err := errors.Join(held.Error, other.appendAuditRows(held, auditEventsAcross(1, 1))); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- write(mainAuditStorage{s}) }()
			select {
			case err := <-done:
				_ = held.Rollback()
				t.Fatalf("the write ended with %v while another connection holds the lock", err)
			case <-time.After(200 * time.Millisecond):
			}
			if err := held.Commit().Error; err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("the write after the lock was released = %v", err)
			}
			if rows := storedAudit(t, s); rows[len(rows)-1].ID != 4 {
				t.Errorf("the chain ends at %d, want 4", rows[len(rows)-1].ID)
			}
			wantIntact(t, s)
		})
	}
}
