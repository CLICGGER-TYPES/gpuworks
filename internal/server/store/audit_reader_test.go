package store

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/auditlog/auditlogtest"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// The reader reads the storage the store records in, and is no way to write
// to it. A store that keeps no events has none.
func TestTheAuditReaderOnlyReads(t *testing.T) {
	memory := &auditlogtest.Memory{}
	other, err := OpenWith(memdb.DSN(t, "other"), bus.New(), OpenOptions{Audit: true, AuditStorage: memory})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	if err := memory.Append(t.Context(), auditEventsAcross(1, 1)); err != nil {
		t.Fatal(err)
	}
	main := newAuditStore(t)
	appendAudit(t, main, auditEventsAcross(1, 1)...)
	for name, s := range map[string]*Store{"main database": main, "another storage": other} {
		r, err := s.AuditReader()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		page, err := r.Query(t.Context(), auditlog.Query{Scope: auditlog.Tenant(1)})
		if err != nil || len(page.Events) != 1 {
			t.Errorf("%s: read %d events, %v", name, len(page.Events), err)
		}
		storage, err := s.auditStorage()
		if err != nil || r.Capabilities() != storage.Capabilities() {
			t.Errorf("%s: the reader declares %+v, %v", name, r.Capabilities(), err)
		}
		if _, writes := r.(auditlog.Storage); writes {
			t.Errorf("%s: the reader can be turned into the storage", name)
		}
	}
	var product *messages.ProductError
	if _, err := newTestStore(t).AuditReader(); !errors.As(err, &product) || product.Code() != messages.ErrorAuditNotEnabled {
		t.Errorf("a store without audit events answered %v, want %s", err, messages.ErrorAuditNotEnabled)
	}
}

// auditListQueries are the lists people read: every combination of the
// filters, for one tenant and for all, by what they filter. An object goes
// without a kind, with one, or with a kind and an id; across all tenants there
// is no action and no object.
func auditListQueries() map[string]auditlog.Query {
	queries := map[string]auditlog.Query{}
	add := func(name string, q auditlog.Query) {
		if q.Validate() == nil {
			queries[name] = q
		}
	}
	for scope, of := range map[string]auditlog.Scope{"tenant": auditlog.Tenant(1), "all": auditlog.AllTenants()} {
		for _, result := range []string{"", auditlog.ResultOK, auditlog.ResultRefused, auditlog.ResultFailed} {
			for filters := range 1 << 6 {
				q, name := auditlog.Query{Scope: of, Result: result}, []string{scope, "result=" + result}
				for bit, f := range []struct {
					name string
					set  func()
				}{
					{"actor", func() { q.ActorUserID = 1 }},
					{"action", func() { q.Action = "deployments.delete" }},
					{"kind", func() { q.ObjectKind = "deployment" }},
					{"id", func() { q.ObjectID = "4" }},
					{"address", func() { q.ClientAddr = "192.0.2.1" }},
					{"credential", func() { q.CredentialRef = "s:1" }},
				} {
					if filters&(1<<bit) != 0 {
						f.set()
						name = append(name, f.name)
					}
				}
				add(strings.Join(name, " "), q)
			}
		}
	}
	return queries
}

// wantAuditListPlans requires that every list, with and without a range and a
// cursor, is one search of one index in the order of the page: no sort and no
// walk of the table. A list a tenant can ask for (auditaccess.TenantFilter has
// no address and no credential) searches by the tenant first, so its time does
// not depend on the events of other tenants.
func wantAuditListPlans(t *testing.T, s *Store, start int64) {
	t.Helper()
	queries := auditListQueries()
	if want := 4*(2*2*3*2*2) + 4*(2*2*2); len(queries) != want {
		t.Fatalf("%d combinations of filters, want %d", len(queries), want)
	}
	for name, q := range queries {
		q.Limit = auditlog.DefaultLimit
		for _, bounds := range []string{"", "range", "cursor", "range and cursor"} {
			q, after := q, (*auditCursor)(nil)
			if strings.Contains(bounds, "range") {
				q.From, q.To = start+1, start+15
			}
			if strings.Contains(bounds, "cursor") {
				after = &auditCursor{at: start + 9, id: 10}
			}
			events := acrossTenants(s.reader()).auditEvents()
			if tenant, one := q.Scope.TenantID(); one {
				in := s.InTenant(TenantID(tenant))
				events = in.auditEvents(in.reader())
			}
			var rows []auditRowRead
			st := selectAuditPage(events.Session(&gorm.Session{DryRun: true}), q, after, nil).Select(auditRowColumns).Find(&rows).Statement
			plan := queryPlan(t, s.DB(), st.SQL.String(), st.Vars)
			index := " USING INDEX " + string(auditIndexFor(q))
			ordered := strings.HasPrefix(plan, "SEARCH ") || (strings.HasPrefix(plan, "SCAN ") && index == " USING INDEX idx_audit_events_at")
			if !ordered || !strings.Contains(plan, index) || strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, ";") {
				t.Errorf("%s, %s:\n plan %s\n want one search%s\n  sql %s", name, bounds, plan, index, st.SQL.String())
			}
			if _, one := q.Scope.TenantID(); one && q.ClientAddr == "" && q.CredentialRef == "" && !strings.Contains(plan, index+" (tenant_id=?") {
				t.Errorf("%s, %s: a tenant's list reads the rows of other tenants:\n plan %s", name, bounds, plan)
			}
		}
	}
}

func TestEveryListOfAuditEventsIsReadInOrder(t *testing.T) {
	s := newAuditStore(t)
	appendAudit(t, s, auditEventsAcross(20, 2)...)
	wantAuditListPlans(t, s, auditTestTime)
}

// The plans stay the same on a large table, and the first page of every list
// comes within the time a reader waits (auditaccess, 5 s), also of a list
// whose filter no event passes. The planner has no statistics, as in
// production, which runs neither ANALYZE nor PRAGMA optimize.
//
//	GPUWORKS_TEST_PERF=1 go test -tags tenantguard -count=1 -v -run '^TestListsOfAMillionAuditEvents$' ./internal/server/store/
func TestListsOfAMillionAuditEvents(t *testing.T) {
	if os.Getenv("GPUWORKS_TEST_PERF") != "1" {
		t.Skip("a table of 1,000,000 events, about 600 MB; set GPUWORKS_TEST_PERF=1 on an idle host to run (full command in the test's doc comment)")
	}
	const events, target = 1_000_000, 5 * time.Second
	s := openAuditStore(t, filepath.Join(t.TempDir(), "gpuworks.db"))
	// The rows are no chain, which a list does not look at. Tenant 1 has nine
	// in ten; one in a hundred is refused, none failed.
	if err := s.DB().Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1000000)
		INSERT INTO audit_events (id, at, tenant_id, actor_kind, actor_user_id, actor_name, action, object_kind, object_id, object_name,
			result, code, request_id, client_addr, credential_ref, hash_version, prev_hash, hash)
		SELECT i, 1766534400000 + i, 1 + (i % 10 = 0), 'session', 1 + i % 40, 'user ' || (i % 40),
			CASE i % 3 WHEN 0 THEN 'deployments.delete' WHEN 1 THEN 'deployments.update' ELSE 'models.delete' END,
			CASE i % 3 WHEN 2 THEN 'model' ELSE 'deployment' END, CAST(i % 3000 AS TEXT), 'object ' || (i % 3000),
			CASE i % 100 WHEN 7 THEN 'refused' ELSE 'ok' END, CASE i % 100 WHEN 7 THEN 'ACTION_NOT_ALLOWED' END,
			'request-' || i, '192.0.2.' || (i % 200), 's:' || (i % 500), 1, randomblob(32), randomblob(32) FROM n`).Error; err != nil {
		t.Fatal(err)
	}
	wantAuditListPlans(t, s, auditTestTime)

	queries := auditListQueries()
	for _, rare := range []struct {
		name string
		q    auditlog.Query
	}{
		{"a kind no event has", auditlog.Query{Scope: auditlog.Tenant(1), ObjectKind: "node"}},
		{"a kind no event has, of successes", auditlog.Query{Scope: auditlog.Tenant(1), ObjectKind: "node", Result: auditlog.ResultOK}},
		{"an actor without events in the tenant", auditlog.Query{Scope: auditlog.Tenant(1), ActorUserID: 1000}},
		{"an action on a kind it has not", auditlog.Query{Scope: auditlog.Tenant(1), Action: "deployments.delete", ObjectKind: "model"}},
	} {
		queries[rare.name] = rare.q
	}
	type timed struct {
		name string
		took time.Duration
	}
	var all []timed
	for name, q := range queries {
		began := time.Now()
		if _, err := (mainAuditStorage{s}).Query(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		all = append(all, timed{name, time.Since(began)})
	}
	slices.SortFunc(all, func(a, b timed) int { return int(b.took - a.took) })
	t.Logf("the slowest of %d lists among %d events: %v", len(all), events, all[:5])
	if !raceDetectorEnabled && all[0].took > target {
		t.Errorf("%s took %v, over the %v a reader waits", all[0].name, all[0].took, target)
	}
}
