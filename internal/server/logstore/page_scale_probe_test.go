package logstore

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The merged-stream probe times the shape GWKS-849 reported: a day of
// 400,000 lines in which the 2, 8 or 64 instances asked for hold 100,000,
// read a page at a time through the window the service page sends. Like
// TestScaleProbe it is a measurement, not a check, and runs on request on an
// idle host:
//
//	GPUWORKS_TEST_PERF=1 go test -count=1 -v -timeout 90m ./internal/server/logstore/ -run '^TestScaleProbeMergedInstances$'
func TestScaleProbeMergedInstances(t *testing.T) {
	if os.Getenv("GPUWORKS_TEST_PERF") != "1" {
		t.Skip("logstore load probe; set GPUWORKS_TEST_PERF=1 on an idle host to run")
	}
	start := time.Date(2026, 3, 1, 0, 0, 10, 0, time.UTC).UnixMilli()
	const dayLines, step = 400_000, 200 // one line every 200 ms: 22 h 13 min
	pad := strings.Repeat("x", 120)
	for _, k := range []int{2, 8, 64} {
		t.Run(fmt.Sprintf("instances=%d", k), func(t *testing.T) {
			st, err := OpenSQLite(filepath.Join(t.TempDir(), "logs.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			asked := make([]string, 0, k)
			for i := range k {
				asked = append(asked, fmt.Sprintf("%032x", i+1))
			}
			batch := make([]Entry, 0, 64)
			for i := range dayLines {
				e := Entry{Node: fmt.Sprintf("node-%d", i%16), Level: LevelInfo, Source: SourceInstance, TimeMS: start + int64(i)*step,
					Line: fmt.Sprintf("line %d %s", i, pad)}
				if i%4 == 0 {
					e.Instance = asked[(i/4)%k] // one line in four is asked for
				} else {
					e.Instance = fmt.Sprintf("%032x", 1000+i%200)
				}
				batch = append(batch, e)
				if len(batch) == cap(batch) || i == dayLines-1 {
					if err := st.Append(batch); err != nil {
						t.Fatal(err)
					}
					batch = batch[:0]
				}
			}
			end := start + dayLines*step
			window := Filter{Instances: asked, FromMS: start, ToMS: end}

			first := func(name string, f Filter) {
				f.Limit = 200
				var d [5]time.Duration
				lines := 0
				for i := range d {
					s := time.Now()
					res, err := st.Search(f)
					if err != nil {
						t.Fatal(err)
					}
					d[i], lines = time.Since(s), len(res.Entries)
				}
				slices.Sort(d[:])
				t.Logf("%-46s %10v (median of 5, %d lines)", name, d[2], lines)
			}
			first("first page of 200, whole day", window)
			first("first page of 200, 40 lines at the day's end", Filter{Instances: asked, FromMS: end - 160*step, ToMS: end})
			first("first page of 200, 40 lines mid-day", Filter{Instances: asked, FromMS: start + dayLines/2*step, ToMS: start + (dayLines/2+160)*step - 1})
			first("first page of 200, errors (none), whole day", Filter{Instances: asked, FromMS: start, ToMS: end, Level: LevelError})

			for _, pageSize := range []int{5000, 200} {
				f := window
				f.Limit = pageSize
				began := time.Now()
				lines, pages := 0, 0
				var slowest time.Duration
				for {
					s := time.Now()
					res, err := st.Search(f)
					if err != nil {
						t.Fatal(err)
					}
					slowest = max(slowest, time.Since(s))
					lines, pages = lines+len(res.Entries), pages+1
					if !res.Truncated {
						break
					}
					last := res.Entries[len(res.Entries)-1]
					f.CursorTS, f.CursorID = last.TimeMS, last.ID
				}
				if lines != dayLines/4 {
					t.Fatalf("the walk gave %d lines, want %d", lines, dayLines/4)
				}
				t.Logf("walk of %d lines, %4d a page: %10v (%d pages, slowest %v)", lines, pageSize, time.Since(began).Round(time.Millisecond), pages, slowest.Round(100*time.Microsecond))
			}
		})
	}
}
