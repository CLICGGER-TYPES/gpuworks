package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
	benchmeta "gpuworks.ai/gpuworks/pkg/bench"
)

// benchmarkListFixture is a router over a store holding seven ended runs,
// ids 1..7: ids 3 and 6 failed, the rest done.
func benchmarkListFixture(t *testing.T) func(query string) *httptest.ResponseRecorder {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, "benchmark_list_page"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for i := 1; i <= 7; i++ {
		state := "done"
		if i%3 == 0 {
			state = "failed"
		}
		if _, err := st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{Name: fmt.Sprintf("run-%d", i), LoadOrigin: "server", State: state, Mode: "grid"}, store.BenchmarkConflictStart); err != nil {
			t.Fatal(err)
		}
	}
	signer, _ := auth.NewTokenSigner("benchmark-list-page", time.Hour)
	token, _ := managementSessionTestToken(t, st, signer, auth.Claims{UserID: 1, Username: "admin", Role: "admin"})
	h := Router(Deps{Store: st, Bus: bus.New(), AuthSigner: signer})
	return func(query string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/v1/benchmarks"+query, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
}

// GET /benchmarks answers one page of the runs, newest first, and never the
// whole history: without page parameters it is page 1 of 50, total counts
// every run the filter matches, and state narrows it on the server.
func TestBenchmarkListIsOnePage(t *testing.T) {
	get := benchmarkListFixture(t)
	for _, c := range []struct {
		query                 string
		ids                   string
		page, pageSize, total int
	}{
		{"", "7 6 5 4 3 2 1", 1, 50, 7},
		{"?page_size=3", "7 6 5", 1, 3, 7},
		{"?page=2&page_size=3", "4 3 2", 2, 3, 7},
		{"?page=3&page_size=3", "1", 3, 3, 7},
		{"?page=9&page_size=3", "", 9, 3, 7},
		{"?state=failed", "6 3", 1, 50, 2},
		{"?state=failed,done&page=2&page_size=5", "2 1", 2, 5, 7},
		{"?state=queued", "", 1, 50, 0},
	} {
		w := get(c.query)
		if w.Code != http.StatusOK {
			t.Fatalf("GET /benchmarks%s = %d %s", c.query, w.Code, w.Body)
		}
		var env map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		keys := make([]string, 0, len(env))
		for key := range env {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		if got := strings.Join(keys, ","); got != "items,page,page_size,total" {
			t.Fatalf("GET /benchmarks%s envelope keys = %s, want items,page,page_size,total", c.query, got)
		}
		if strings.TrimSpace(string(env["items"])) == "null" {
			t.Fatalf("GET /benchmarks%s: items is null, want an array", c.query)
		}
		var items []struct {
			ID uint `json:"id"`
		}
		if err := json.Unmarshal(env["items"], &items); err != nil {
			t.Fatal(err)
		}
		ids := make([]string, len(items))
		for i, item := range items {
			ids[i] = fmt.Sprint(item.ID)
		}
		want := fmt.Sprintf("ids %q page %d page_size %d total %d", c.ids, c.page, c.pageSize, c.total)
		got := fmt.Sprintf("ids %q page %s page_size %s total %s", strings.Join(ids, " "), env["page"], env["page_size"], env["total"])
		if got != want {
			t.Errorf("GET /benchmarks%s: %s, want %s", c.query, got, want)
		}
	}
}

// A page, page size, state or filter the list does not have is refused with
// its code and parameters, not ignored: an ignored filter would answer with
// every run and read as the filter's result.
func TestBenchmarkListRefusesWhatItCannotAnswer(t *testing.T) {
	get := benchmarkListFixture(t)
	for _, c := range []struct{ query, want string }{
		{"?page=0", `{"code":"LIST_PAGE_INVALID","params":{"max_page_size":200,"name":"page","value":"0"}}`},
		{"?page=x", `{"code":"LIST_PAGE_INVALID","params":{"max_page_size":200,"name":"page","value":"x"}}`},
		{"?page_size=201", `{"code":"LIST_PAGE_INVALID","params":{"max_page_size":200,"name":"page_size","value":"201"}}`},
		{"?page_size=0", `{"code":"LIST_PAGE_INVALID","params":{"max_page_size":200,"name":"page_size","value":"0"}}`},
		{"?state=finished", `{"code":"LIST_FILTER_INVALID","params":{"name":"state","value":"finished"}}`},
		{"?q=grid", `{"code":"LIST_FILTER_INVALID","params":{"name":"q","value":"grid"}}`},
	} {
		w := get(c.query)
		var body struct {
			Code   string         `json:"code"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("GET /benchmarks%s: %v (%s)", c.query, err, w.Body)
		}
		got, _ := json.Marshal(body)
		if w.Code != http.StatusBadRequest || string(got) != c.want {
			t.Errorf("GET /benchmarks%s = %d %s, want 400 %s", c.query, w.Code, got, c.want)
		}
	}
}

// The state filter takes exactly the statuses the dictionary offers the
// console, so every status it shows can be filtered by.
func TestBenchmarkListStatesAreTheDictionaryStatuses(t *testing.T) {
	var dictionary []string
	for _, status := range benchmeta.Dictionary().Statuses {
		dictionary = append(dictionary, status.Value)
	}
	if !slices.Equal(dictionary, benchmarkRunStates) {
		t.Fatalf("list states %v, dictionary statuses %v", benchmarkRunStates, dictionary)
	}
}
