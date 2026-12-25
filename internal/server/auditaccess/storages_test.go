package auditaccess

import (
	"context"
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/auditlog/auditlogtest"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

const (
	testMaster = "the master secret of these tests"
	// testTime is when the first event of these tests happened.
	testTime = 1_766_534_400_000
)

// kept is a store with its audit events in one of the storages, as the reader
// meets it.
type kept struct {
	st *store.Store
	// add stores events with the times they carry.
	add func(...auditlog.Event)
	// fail makes every query fail, and block makes it wait.
	fail  func()
	block func() (release func())
}

// onEachStorage runs test with the events in the main database and with them
// in a storage that has none of its abilities.
func onEachStorage(t *testing.T, test func(t *testing.T, k kept)) {
	t.Run("main database", func(t *testing.T) { test(t, inMainDatabase(t)) })
	t.Run("another storage", func(t *testing.T) {
		memory := &auditlogtest.Memory{}
		test(t, kept{
			st: openStore(t, store.OpenOptions{Audit: true, AuditStorage: memory}),
			add: func(events ...auditlog.Event) {
				if err := memory.Append(t.Context(), events); err != nil {
					t.Fatal(err)
				}
			},
			fail:  func() { memory.Fail(auditlogtest.OpQuery, errors.New("dial db.internal: password hunter2 refused")) },
			block: func() func() { return memory.Block(auditlogtest.OpQuery) },
		})
	})
}

func openStore(t *testing.T, o store.OpenOptions) *store.Store {
	t.Helper()
	st, err := store.OpenWith(memdb.DSN(t, ""), bus.New(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// inMainDatabase writes the rows itself: the store records events only at the
// present time. The rows are no hash chain, which a read does not look at.
func inMainDatabase(t *testing.T) kept {
	st := openStore(t, store.OpenOptions{Audit: true})
	exec := func(sql string, args ...any) {
		t.Helper()
		if err := st.DB().Exec(sql, args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	return kept{
		st: st,
		add: func(events ...auditlog.Event) {
			t.Helper()
			batch, err := auditlog.NormalizeBatch(events)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range batch {
				exec(`INSERT INTO audit_events (id, at, tenant_id, actor_kind, actor_user_id, actor_name, on_behalf_of,
					action, object_kind, object_id, object_name, result, code, retention_days_before, retention_days_after,
					request_id, client_addr, peer_addr, credential_ref, hash_version, prev_hash, hash)
					VALUES ((SELECT coalesce(max(id), 0) + 1 FROM audit_events), ?, ?, ?, nullif(?, 0), ?, nullif(?, ''),
					?, nullif(?, ''), nullif(?, ''), nullif(?, ''), ?, nullif(?, ''), ?, ?,
					nullif(?, ''), nullif(?, ''), nullif(?, ''), nullif(?, ''), 1, zeroblob(32), zeroblob(32))`,
					e.At, e.TenantID, e.ActorKind, e.ActorUserID, e.ActorName, e.OnBehalfOf,
					e.Action, e.ObjectKind, e.ObjectID, e.ObjectName, e.Result, e.Code, e.RetentionDaysBefore, e.RetentionDaysAfter,
					e.RequestID, e.ClientAddr, e.PeerAddr, e.CredentialRef)
			}
		},
		fail: func() { exec("ALTER TABLE audit_events RENAME TO audit_events_away") },
		block: func() func() {
			// An in-memory database has one connection, for reads as well.
			tx := st.DB().Begin()
			if tx.Error != nil {
				t.Fatal(tx.Error)
			}
			return func() { tx.Rollback() }
		},
	}
}

func readerOf(t *testing.T, st *store.Store, master string) *Reader {
	t.Helper()
	r, err := NewReader(st.AuditReader, master)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// answers is a storage that gives one answer to every query.
type answers struct {
	page auditlog.Page
	err  error
}

func (answers) Capabilities() auditlog.Capabilities { return auditlog.Capabilities{} }

func (a answers) Query(context.Context, auditlog.Query) (auditlog.Page, error) { return a.page, a.err }

func readerOn(t *testing.T, storage auditlog.Reader) *Reader {
	t.Helper()
	r, err := NewReader(func() (auditlog.Reader, error) { return storage, nil }, testMaster)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
