package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/auditlog/auditlogtest"
)

// mainAuditHarness is the main database's storage under the contract suite.
// Its failures are the database's own, met by the real statements.
// A write is blocked by holder, or by a transaction of the store's own when
// holder is nil, and a query by transactions on every connection it could use.
func mainAuditHarness(t testing.TB, s, holder *Store) auditlogtest.Harness {
	t.Helper()
	storage, err := s.auditStorage()
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string) {
		if err := s.DB().Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	return auditlogtest.Harness{Storage: storage, BreakAppendAfter: func(n int) func() {
		var stored int64
		if err := s.DB().Raw("SELECT count(*) FROM audit_events").Scan(&stored).Error; err != nil {
			t.Fatal(err)
		}
		exec(fmt.Sprintf("CREATE TRIGGER broken BEFORE INSERT ON audit_events WHEN (SELECT count(*) FROM audit_events) >= %d BEGIN SELECT RAISE(ABORT, 'broken'); END", stored+int64(n)))
		return func() { exec("DROP TRIGGER broken") }
	}, Block: func(op auditlogtest.Op) func() {
		if op == auditlogtest.OpQuery {
			return holdReaders(t, s)
		}
		held := s.db
		if holder != nil {
			held = holder.db
		}
		// The store has one writer connection, and the file one write lock.
		held = held.Begin()
		if err := errors.Join(held.Error, held.Exec("UPDATE cluster_identities SET id = id WHERE 0").Error); err != nil {
			t.Fatal(err)
		}
		return func() { held.Rollback() }
	}, Break: func(op auditlogtest.Op) func() {
		switch op {
		case auditlogtest.OpAppend:
			exec("CREATE TRIGGER broken BEFORE INSERT ON audit_events BEGIN SELECT RAISE(ABORT, 'broken'); END")
			return func() { exec("DROP TRIGGER broken") }
		case auditlogtest.OpPrune:
			exec("CREATE TRIGGER broken BEFORE DELETE ON audit_events BEGIN SELECT RAISE(ABORT, 'broken'); END")
			return func() { exec("DROP TRIGGER broken") }
		}
		exec("ALTER TABLE audit_events RENAME TO audit_events_away")
		return func() { exec("ALTER TABLE audit_events_away RENAME TO audit_events") }
	}}
}

// holdReaders takes every connection the store reads with.
func holdReaders(t testing.TB, s *Store) (release func()) {
	t.Helper()
	pool, err := s.reader().DB()
	if err != nil {
		t.Fatal(err)
	}
	var held []*gorm.DB
	for range pool.Stats().MaxOpenConnections {
		tx := s.reader().Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		held = append(held, tx)
	}
	return func() {
		for _, tx := range held {
			tx.Rollback()
		}
	}
}

// The main database keeps the contract of every audit storage, in memory and
// on a file, where reads have a pool of their own. In memory a blocked write
// waits for the store's one writer connection; on the file it waits for the
// write lock, which another opening of the file holds as another process would:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run TestTheMainDatabaseKeepsTheAuditContract ./internal/server/store/
func TestTheMainDatabaseKeepsTheAuditContract(t *testing.T) {
	t.Run("in memory", func(t *testing.T) {
		auditlogtest.Run(t, func(tb testing.TB) auditlogtest.Harness {
			return mainAuditHarness(tb, newAuditStore(tb.(*testing.T)), nil)
		})
	})
	t.Run("file", func(t *testing.T) {
		auditlogtest.Run(t, func(tb testing.TB) auditlogtest.Harness {
			path := filepath.Join(tb.TempDir(), "gpuworks.db")
			return mainAuditHarness(tb, openAuditStore(tb.(*testing.T), path), openAuditStore(tb.(*testing.T), path))
		})
	})
}

type sentStatement struct {
	sql  string
	vars []any
}

// auditStatements are the reads fn makes, as they were sent.
func auditStatements(t *testing.T, db *gorm.DB, fn func()) []sentStatement {
	t.Helper()
	var sent []sentStatement
	const hook = "test:audit_statements"
	if err := db.Callback().Query().After("gorm:query").Register(hook, func(tx *gorm.DB) {
		sent = append(sent, sentStatement{tx.Statement.SQL.String(), slices.Clone(tx.Statement.Vars)})
	}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Callback().Query().Remove(hook) }()
	fn()
	return sent
}

// Each filter is read through its index, in both orders, without a sort. A
// range of time, and a cursor, bound the index at both ends.
func TestAuditQueriesUseTheirIndex(t *testing.T) {
	s := newAuditStore(t)
	appendAudit(t, s, auditEventsAcross(20, 2)...)
	storage := mainAuditStorage{s}
	one, all := auditlog.Tenant(1), auditlog.AllTenants()
	for _, c := range []struct {
		name string
		q    auditlog.Query
		plan string // the index and the columns it is searched by
	}{
		{"a tenant", auditlog.Query{Scope: one}, "idx_audit_events_tenant_at (tenant_id=?"},
		{"an action", auditlog.Query{Scope: one, Action: "deployments.delete"}, "idx_audit_events_tenant_action_at (tenant_id=? AND action=?"},
		{"an object", auditlog.Query{Scope: one, ObjectKind: "deployment", ObjectID: "4"}, "idx_audit_events_tenant_object_at (tenant_id=? AND object_kind=? AND object_id=?"},
		{"an object kind", auditlog.Query{Scope: one, ObjectKind: "deployment"}, "idx_audit_events_tenant_at (tenant_id=?"},
		{"an actor of a tenant", auditlog.Query{Scope: one, ActorUserID: 1}, "idx_audit_events_tenant_at (tenant_id=?"},
		{"an action of an actor of a tenant", auditlog.Query{Scope: one, ActorUserID: 1, Action: "deployments.delete"}, "idx_audit_events_tenant_action_at (tenant_id=? AND action=?"},
		{"an address of a tenant", auditlog.Query{Scope: one, ClientAddr: "192.0.2.1"}, "idx_audit_events_client_at (client_addr=?"},
		{"a credential of a tenant", auditlog.Query{Scope: one, CredentialRef: "c1"}, "idx_audit_events_credential_at (credential_ref=?"},
		{"refusals of a tenant", auditlog.Query{Scope: one, Result: auditlog.ResultRefused}, "idx_audit_events_tenant_result_at (tenant_id=? AND result=?"},
		{"failures of a tenant", auditlog.Query{Scope: one, Result: auditlog.ResultFailed}, "idx_audit_events_tenant_result_at (tenant_id=? AND result=?"},
		{"successes of a tenant", auditlog.Query{Scope: one, Result: auditlog.ResultOK}, "idx_audit_events_tenant_at (tenant_id=?"},
		{"every tenant", auditlog.Query{Scope: all}, "idx_audit_events_at"},
		{"an actor", auditlog.Query{Scope: all, ActorUserID: 1}, "idx_audit_events_actor_at (actor_user_id=?"},
		{"an address", auditlog.Query{Scope: all, ClientAddr: "192.0.2.1"}, "idx_audit_events_client_at (client_addr=?"},
		{"a credential", auditlog.Query{Scope: all, CredentialRef: "c1"}, "idx_audit_events_credential_at (credential_ref=?"},
		{"refusals", auditlog.Query{Scope: all, Result: auditlog.ResultRefused}, "idx_audit_events_result_at (result=?"},
		{"failures", auditlog.Query{Scope: all, Result: auditlog.ResultFailed}, "idx_audit_events_result_at (result=?"},
		{"successes", auditlog.Query{Scope: all, Result: auditlog.ResultOK}, "idx_audit_events_at"},
		{"an object by an actor", auditlog.Query{Scope: one, ObjectKind: "deployment", ObjectID: "4", ActorUserID: 1, Action: "deployments.delete"},
			"idx_audit_events_tenant_object_at (tenant_id=? AND object_kind=? AND object_id=?"},
	} {
		for _, order := range []auditlog.Order{auditlog.NewestFirst, auditlog.OldestFirst} {
			for _, bounds := range []string{"", "range", "cursor", "range and cursor"} {
				q := c.q
				q.Order, q.Limit = order, 5
				if strings.Contains(bounds, "range") {
					q.From, q.To = auditTestTime+1, auditTestTime+15
				}
				if strings.Contains(bounds, "cursor") {
					q.After = auditCursor{at: auditTestTime + 9, id: 10}.text(order)
				}
				sent := auditStatements(t, s.DB(), func() {
					if _, err := storage.Query(t.Context(), q); err != nil {
						t.Fatalf("%s: %v", c.name, err)
					}
				})
				if len(sent) != 1 {
					t.Fatalf("%s: %d statements, want one", c.name, len(sent))
				}
				plan := queryPlan(t, s.DB(), sent[0].sql, sent[0].vars)
				want := c.plan
				switch bounds {
				case "range", "range and cursor":
					want = boundedPlan(want, "at>? AND at<?")
				case "cursor":
					want = boundedPlan(want, map[auditlog.Order]string{auditlog.NewestFirst: "at<?", auditlog.OldestFirst: "at>?"}[order])
				}
				if !strings.Contains(plan, " USING INDEX "+want) || strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, ";") {
					t.Errorf("%s, order %d, %s:\n plan %s\n want %s\n  sql %s", c.name, order, bounds, plan, want, sent[0].sql)
				}
			}
		}
	}
}

// boundedPlan is the plan of a search of the index that is bounded in time
// as well.
func boundedPlan(plan, times string) string {
	if strings.Contains(plan, "(") {
		return plan + " AND " + times + ")"
	}
	return plan + " (" + times + ")"
}

// A query whose index is missing is an error, not a walk of the table.
func TestAnAuditQueryWithoutItsIndexFails(t *testing.T) {
	s := newAuditStore(t)
	if err := s.DB().Exec("DROP INDEX idx_audit_events_actor_at").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := (mainAuditStorage{s}).Query(t.Context(), auditlog.Query{Scope: auditlog.AllTenants(), ActorUserID: 1}); err == nil {
		t.Fatal("the query found another way to read")
	}
}

// A cursor that is not exactly one this storage made is refused.
func TestAuditCursorsAreReadStrictly(t *testing.T) {
	good := auditCursor{at: 5, id: 7}
	text := good.text(auditlog.OldestFirst)
	if got, err := readAuditCursor(text, auditlog.OldestFirst); err != nil || *got != good {
		t.Fatalf("cursor came back as %+v, %v", got, err)
	}
	for name, bad := range map[string]auditlog.Cursor{
		"longer": text + "AAAA", "cut": text[:len(text)-1], "no time": auditCursor{id: 7}.text(auditlog.OldestFirst),
		"no id": auditCursor{at: 5}.text(auditlog.OldestFirst), "an id no row has": auditCursor{at: 5, id: 1 << 63}.text(auditlog.OldestFirst),
	} {
		if got, err := readAuditCursor(bad, auditlog.OldestFirst); !errors.Is(err, auditlog.ErrCursorInvalid) {
			t.Errorf("a cursor that is %s = %+v, %v; want ErrCursorInvalid", name, got, err)
		}
	}
}

// A page of the few failures in a large table does not walk the table.
//
//	GPUWORKS_TEST_PERF=1 go test -tags tenantguard -count=1 -v -run '^TestRareAuditFailuresAreFoundQuickly$' ./internal/server/store/
func TestRareAuditFailuresAreFoundQuickly(t *testing.T) {
	if os.Getenv("GPUWORKS_TEST_PERF") != "1" {
		t.Skip("a table of 200,000 events; set GPUWORKS_TEST_PERF=1 on an idle host to run (full command in the test's doc comment)")
	}
	const events, target = 200_000, 20 * time.Millisecond
	s := openAuditStore(t, filepath.Join(t.TempDir(), "gpuworks.db"))
	for n := 0; n < events; n += 10 * auditlog.MaxBatch {
		if err := s.db.Transaction(func(tx *gorm.DB) error {
			for b := range 10 {
				batch := auditEventsAcross(auditlog.MaxBatch, 3)
				for i := range batch {
					batch[i].At += int64(n + b*auditlog.MaxBatch)
				}
				if n == 0 && b == 0 {
					for i := range 5 {
						batch[i].Result, batch[i].Code, batch[i].ObjectID = auditlog.ResultFailed, "INTERNAL_ERROR", fmt.Sprint("failed ", i)
					}
				}
				if err := s.appendAuditRows(tx, batch); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for name, scope := range map[string]auditlog.Scope{"all tenants": auditlog.AllTenants(), "one tenant": auditlog.Tenant(1)} {
		q := auditlog.Query{Scope: scope, Result: auditlog.ResultFailed}
		var took []time.Duration
		for range 5 {
			began := time.Now()
			page, err := (mainAuditStorage{s}).Query(t.Context(), q)
			took = append(took, time.Since(began))
			if err != nil || len(page.Events) == 0 || page.Next != "" {
				t.Fatalf("%s: %d events, next %q, %v", name, len(page.Events), page.Next, err)
			}
		}
		slices.Sort(took)
		t.Logf("failures of %s among %d events: %v", name, events, took)
		if !raceDetectorEnabled && took[len(took)/2] > target {
			t.Errorf("%s: median %v, over the %v target", name, took[len(took)/2], target)
		}
	}
}
