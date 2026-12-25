package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// Run with the tag that compiles the dynamic tenant check in, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestBenchmarkRunPage' ./internal/server/store/

func seedBenchmarkRunPage(t *testing.T, st *Store) (first, second *TenantStore) {
	t.Helper()
	first, second = st.InTenant(DefaultTenantID), secondTenant(t, st)
	// Ids 1..12 in the first tenant: every third is failed, the rest done.
	// One run of another tenant.
	for i := 1; i <= 12; i++ {
		state := "done"
		if i%3 == 0 {
			state = "failed"
		}
		if _, err := first.CreateBenchmarkRun(&BenchmarkRun{Name: fmt.Sprintf("run-%02d", i), LoadOrigin: "server", State: state, Mode: "grid"}, BenchmarkConflictStart); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := second.CreateBenchmarkRun(&BenchmarkRun{Name: "theirs", LoadOrigin: "server", State: "done", Mode: "grid"}, BenchmarkConflictStart); err != nil {
		t.Fatal(err)
	}
	return first, second
}

// A page of runs is the requested window of the tenant's matching runs,
// newest first, with the count of every match; a window past the end is
// empty and still counted, and another tenant's run is neither listed nor
// counted.
func TestBenchmarkRunPageIsAWindowOfTheMatchingRuns(t *testing.T) {
	st := newTestStore(t)
	first, second := seedBenchmarkRunPage(t, st)
	for _, c := range []struct {
		name          string
		filter        BenchmarkRunFilter
		offset, limit int
		want          string
		total         int64
	}{
		{"first page", BenchmarkRunFilter{}, 0, 5, "12 11 10 9 8", 12},
		{"last, short page", BenchmarkRunFilter{}, 10, 5, "2 1", 12},
		{"past the end", BenchmarkRunFilter{}, 15, 5, "", 12},
		{"one state", BenchmarkRunFilter{States: []string{"failed"}}, 0, 3, "12 9 6", 4},
		{"two states", BenchmarkRunFilter{States: []string{"failed", "done"}}, 5, 2, "7 6", 12},
		{"two states, first page", BenchmarkRunFilter{States: []string{"done", "failed"}}, 0, 4, "12 11 10 9", 12},
		{"two states, past the end", BenchmarkRunFilter{States: []string{"done", "failed"}}, 12, 4, "", 12},
		{"a state named twice counts once", BenchmarkRunFilter{States: []string{"failed", "failed"}}, 0, 9, "12 9 6 3", 4},
		{"a state nothing is in", BenchmarkRunFilter{States: []string{"queued"}}, 0, 5, "", 0},
		{"two states nothing is in", BenchmarkRunFilter{States: []string{"queued", "running"}}, 0, 5, "", 0},
	} {
		runs, total, err := first.BenchmarkRunPage(c.filter, c.offset, c.limit)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		ids := make([]string, len(runs))
		for i, run := range runs {
			ids[i] = fmt.Sprint(run.ID)
		}
		if got := strings.Join(ids, " "); got != c.want || total != c.total {
			t.Errorf("%s: runs %q total %d, want %q total %d", c.name, got, total, c.want, c.total)
		}
		if runs == nil {
			t.Errorf("%s: an empty page is a nil slice", c.name)
		}
	}
	runs, total, err := second.BenchmarkRunPage(BenchmarkRunFilter{}, 0, 50)
	if err != nil || total != 1 || len(runs) != 1 || runs[0].Name != "theirs" {
		t.Fatalf("second tenant's page = %+v total %d (%v), want only its own run", runs, total, err)
	}
}

// What a page read may do to benchmark_runs: look rows up by an index whose
// every term is an equality (the tenant, or the tenant and one state) or by
// id. Such a read walks the index in id order and stops at its LIMIT, so it
// reads exactly the rows it returns; a plan that scans, sorts, or walks the
// tenant's index testing each row's state reads the tenant's history.
var benchmarkRunPagePlans = []string{
	"SEARCH benchmark_runs USING INDEX idx_benchmark_runs_tenant (tenant_id=?)",
	"SEARCH benchmark_runs USING COVERING INDEX idx_benchmark_runs_tenant (tenant_id=?)",
	"SEARCH benchmark_runs USING INDEX idx_benchmark_runs_tenant_state (tenant_id=? AND state=?)",
	"SEARCH benchmark_runs USING COVERING INDEX idx_benchmark_runs_tenant_state (tenant_id=? AND state=?)",
	"SEARCH benchmark_runs USING INTEGER PRIMARY KEY (rowid=?)",
	"SEARCH benchmark_runs USING INDEX idx_benchmark_runs_tenant (tenant_id=? AND rowid=?)",
}

// checkBenchmarkRunPagePlans fails for a statement of plans that is not one
// of benchmarkRunPagePlans, and returns the rows the statements that are not
// counts returned, summed: with those plans, the rows the page read.
func checkBenchmarkRunPagePlans(t *testing.T, name string, plans []executedPlan) (read int64) {
	t.Helper()
	if len(plans) == 0 {
		t.Fatalf("%s: no statement was recorded", name)
	}
	for _, p := range plans {
		t.Logf("%s: %s => %v (%d rows)", name, p.SQL, p.Plan, p.Rows)
		if len(p.Plan) != 1 || !slices.Contains(benchmarkRunPagePlans, p.Plan[0]) {
			t.Errorf("%s: %s\n\tplan %v is not an equality walk of a tenant index or an id lookup", name, p.SQL, p.Plan)
		}
		// A statement that names states must be answered by the state
		// index: walking the tenant's index and testing each row's state
		// is the same plan line as the unfiltered page, and reads history.
		if strings.Contains(p.SQL, "state") && len(p.Plan) == 1 && !strings.Contains(p.Plan[0], "state=?") {
			t.Errorf("%s: %s\n\ttests the state of every row it walks: %v", name, p.SQL, p.Plan)
		}
		if strings.Contains(p.SQL, "count(") {
			if !strings.Contains(p.Plan[0], "COVERING INDEX") {
				t.Errorf("%s: the count reads the table's rows: %v", name, p.Plan)
			}
			continue
		}
		if !strings.Contains(p.SQL, "LIMIT") && !strings.Contains(p.Plan[0], "rowid=?") {
			t.Errorf("%s: an index walk with no LIMIT: %s", name, p.SQL)
		}
		read += p.Rows
	}
	return read
}

// The statements a page runs, as the planner plans them on a database that
// keeps no statistics (production runs neither ANALYZE nor PRAGMA optimize):
// unfiltered, with one state and with several, each is an equality walk of a
// tenant index cut by LIMIT, and each count reads an index alone.
func TestBenchmarkRunPagePlansReadOnlyThePage(t *testing.T) {
	st := newTestStore(t)
	first, _ := seedBenchmarkRunPage(t, st)
	for _, c := range []struct {
		name   string
		filter BenchmarkRunFilter
	}{
		{"unfiltered", BenchmarkRunFilter{}},
		{"one state", BenchmarkRunFilter{States: []string{"failed"}}},
		{"two states", BenchmarkRunFilter{States: []string{"failed", "done"}}},
		{"every state", BenchmarkRunFilter{States: []string{"queued", "pending", "running", "done", "failed", "canceled"}}},
	} {
		plans := executedPlans(t, st.reader(), func() {
			if _, _, err := first.BenchmarkRunPage(c.filter, 2, 5); err != nil {
				t.Fatal(err)
			}
		})
		checkBenchmarkRunPagePlans(t, c.name, plans)
	}
}

// Rare states in a long history: 4000 finished runs and two open ones, the
// newest and the oldest. A page of the open ones must not walk the finished
// ones to find them: every statement is an equality walk (see
// benchmarkRunPagePlans), and together they return, and so read, no more
// rows than one page per state plus the page itself. No statistics are
// gathered, as in production.
func TestBenchmarkRunPageOfRareStatesDoesNotReadTheHistory(t *testing.T) {
	st := newTestStore(t)
	first := st.InTenant(DefaultTenantID)
	const history = 4000
	if err := st.DB().Exec(`WITH RECURSIVE n(i) AS (SELECT 2 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO benchmark_runs (id, tenant_id, name, load_origin, state, mode, created_at, updated_at)
		SELECT i, ?, 'finished-' || i, 'server', CASE WHEN i % 7 = 0 THEN 'failed' ELSE 'done' END, 'grid', '2026-12-01 00:00:00', '2026-12-01 00:00:00' FROM n`,
		history+1, DefaultTenantID).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Exec(`INSERT INTO benchmark_runs (id, tenant_id, name, load_origin, state, mode, created_at, updated_at) VALUES
		(1, ?, 'oldest-queued', 'server', 'queued', 'grid', '2026-12-01 00:00:00', '2026-12-01 00:00:00'),
		(?, ?, 'newest-running', 'server', 'running', 'grid', '2026-12-01 00:00:00', '2026-12-01 00:00:00')`,
		DefaultTenantID, history+2, DefaultTenantID).Error; err != nil {
		t.Fatal(err)
	}
	const limit = 20
	for _, c := range []struct {
		name   string
		states []string
		offset int
		want   string
		total  int64
		// maxRead is the most rows the page may read: limit ids per state
		// walked, then the page's rows.
		maxRead int64
	}{
		{"two rare states", []string{"queued", "running"}, 0, fmt.Sprintf("%d 1", history+2), 2, 2 + 2},
		{"three states, one of them empty", []string{"queued", "pending", "running"}, 0, fmt.Sprintf("%d 1", history+2), 2, 2 + 2},
		{"a rare and a common state", []string{"running", "failed"}, 0, "", history/7 + 1, 1 + limit + limit},
		{"a rare and a common state, third page", []string{"running", "failed"}, 2 * limit, "", history/7 + 1, 1 + 3*limit + limit},
		{"past the end", []string{"queued", "running"}, 40, "", 2, 0},
	} {
		var runs []BenchmarkRun
		var total int64
		plans := executedPlans(t, st.reader(), func() {
			var err error
			if runs, total, err = first.BenchmarkRunPage(BenchmarkRunFilter{States: c.states}, c.offset, limit); err != nil {
				t.Fatal(err)
			}
		})
		if read := checkBenchmarkRunPagePlans(t, c.name, plans); read > c.maxRead {
			t.Errorf("%s: the page read %d rows, want at most %d", c.name, read, c.maxRead)
		}
		if total != c.total {
			t.Errorf("%s: total %d, want %d", c.name, total, c.total)
		}
		ids := make([]string, len(runs))
		for i, run := range runs {
			ids[i] = fmt.Sprint(run.ID)
			if !slices.Contains(c.states, run.State) {
				t.Errorf("%s: run %d is %s", c.name, run.ID, run.State)
			}
			if i > 0 && runs[i-1].ID <= run.ID {
				t.Errorf("%s: the page is not newest first: %v", c.name, ids)
			}
		}
		if c.want != "" && strings.Join(ids, " ") != c.want {
			t.Errorf("%s: runs %q, want %q", c.name, strings.Join(ids, " "), c.want)
		}
	}
	// The merged page is the page one query over both states would give.
	merged, _, err := first.BenchmarkRunPage(BenchmarkRunFilter{States: []string{"running", "failed"}}, 2*limit, limit)
	if err != nil {
		t.Fatal(err)
	}
	var want []uint
	if err := st.DB().Raw(`SELECT id FROM benchmark_runs WHERE tenant_id = ? AND state IN ('running', 'failed') ORDER BY id DESC LIMIT ? OFFSET ?`, DefaultTenantID, limit, 2*limit).Scan(&want).Error; err != nil {
		t.Fatal(err)
	}
	got := make([]uint, len(merged))
	for i, run := range merged {
		got[i] = run.ID
	}
	if !slices.Equal(got, want) || len(want) != limit {
		t.Fatalf("merged page %v, one query gives %v", got, want)
	}
}
