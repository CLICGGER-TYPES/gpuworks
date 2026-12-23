package api

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// setPointDetail points the fixture's point at path (empty for none).
func (f timelineHTTPFixture) setPointDetail(t *testing.T, path string) {
	t.Helper()
	if err := f.store.SetBenchmarkPointDetail(f.run.TenantID, f.run.ID, 1, path); err != nil {
		t.Fatal(err)
	}
}

func assertTimelineWire(t *testing.T, f timelineHTTPFixture, want string) {
	t.Helper()
	rec := f.request(http.MethodGet, f.path, f.token)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var got, expected any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("wire mismatch\ngot  %s\nwant %s", rec.Body.String(), want)
	}
}

// A settled point without whole detail reads as incomplete, on the exact
// wire the console reads; detail that may still arrive or replicate keeps
// unavailable (ADR 0118 decision 7).
func TestBenchmarkRequestTimelineIncompleteWire(t *testing.T) {
	f := newTimelineHTTPFixture(t, true, timelineWireRecord+"\n")
	root := f.artifactRoot(t)
	f.setPointDetail(t, "")
	assertTimelineWire(t, f, `{"status":"incomplete","records":[]}`)

	// A fragment an older writer registered under the fixed name (no gzip
	// header) is no detail.
	fragment := filepath.Join(root, fmt.Sprintf("run-%d-point-1.jsonl.gz", f.run.ID))
	if err := os.WriteFile(fragment, []byte("no gzip header here"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.setPointDetail(t, fragment)
	assertTimelineWire(t, f, `{"status":"incomplete","records":[]}`)

	// A run still in progress may still receive the point's detail.
	running, err := f.store.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{Name: "live", State: "running", Mode: "grid", Model: "fixture-model", KeepDetail: true}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.InTenant(store.DefaultTenantID).UpsertBenchmarkPoint(&store.BenchmarkPoint{RunID: running.ID, Seq: 1, State: "done"}); err != nil {
		t.Fatal(err)
	}
	live := f
	live.path = fmt.Sprintf("/api/v1/benchmarks/%d/points/1/timeline", running.ID)
	assertTimelineWire(t, live, `{"status":"unavailable","records":[]}`)
}

// artifactRoot is the fixture's artifact directory, where its detail lives.
func (f timelineHTTPFixture) artifactRoot(t *testing.T) string {
	t.Helper()
	if f.artifacts == "" {
		t.Fatal("fixture has no artifact directory")
	}
	return f.artifacts
}

// The run DTO carries the sink's warning code as a plain string, and the
// report names the cause only when the run holds it.
func TestBenchmarkDetailPartsMissingWarningWireAndReport(t *testing.T) {
	f := newTimelineHTTPFixture(t, true, timelineWireRecord+"\n")
	f.setPointDetail(t, "")
	unknown := f.request(http.MethodGet, fmt.Sprintf("/api/v1/benchmarks/%d/report?format=markdown", f.run.ID), f.token)
	if unknown.Code != http.StatusOK || !strings.Contains(unknown.Body.String(), "Request detail: incomplete; retained records=0. Request detail is incomplete; the cause is unknown.") {
		t.Fatalf("report without the warning=%d %s", unknown.Code, unknown.Body.String())
	}
	if err := f.store.AddBenchmarkWarning(f.run.ID, proto.BenchmarkWarningDetailPartsMissing); err != nil {
		t.Fatal(err)
	}
	rec := f.request(http.MethodGet, fmt.Sprintf("/api/v1/benchmarks/%d", f.run.ID), f.token)
	var run struct {
		Warnings json.RawMessage `json:"warnings"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &run) != nil || string(run.Warnings) != `["BENCHMARK_DETAIL_PARTS_MISSING"]` {
		t.Fatalf("run=%d %s", rec.Code, rec.Body.String())
	}
	for format, want := range map[string]string{
		"markdown": "Request detail: incomplete; retained records=0. Request detail is incomplete: some detail parts did not reach the control-plane member that stores this point.",
		"csv":      "incomplete",
	} {
		report := f.request(http.MethodGet, fmt.Sprintf("/api/v1/benchmarks/%d/report?format=%s", f.run.ID, format), f.token)
		if report.Code != http.StatusOK || !strings.Contains(report.Body.String(), want) || !strings.Contains(report.Body.String(), "BENCHMARK_DETAIL_PARTS_MISSING") {
			t.Fatalf("%s report=%d %s", format, report.Code, report.Body.String())
		}
	}
}

// The download serves only a whole gzip stream; a fragment, a missing file
// and no detail at all are 404 (ADR 0118 decision 9).
func TestBenchmarkDetailDownloadServesOnlyWholeStreams(t *testing.T) {
	f := newTimelineHTTPFixture(t, true, timelineWireRecord+"\n")
	path := fmt.Sprintf("/api/v1/benchmarks/%d/points/1/detail", f.run.ID)
	whole := f.request(http.MethodGet, path, f.token)
	if whole.Code != http.StatusOK || whole.Header().Get("Content-Type") != "application/gzip" {
		t.Fatalf("whole=%d %s", whole.Code, whole.Body.String())
	}
	if gz, err := gzip.NewReader(bytes.NewReader(whole.Body.Bytes())); err != nil {
		t.Fatal(err)
	} else if _, err := gz.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	point, err := f.store.GetBenchmarkPoint(f.run.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	full, err := os.ReadFile(filepath.Join(f.artifactRoot(t), point.DetailPath))
	if err != nil {
		t.Fatal(err)
	}
	// Names the point's own detail could have, so only the bytes decide.
	named := func(digit string) string {
		return filepath.Join(f.artifactRoot(t), fmt.Sprintf("run-%d-point-1-%s.jsonl.gz", f.run.ID, strings.Repeat(digit, 64)))
	}
	prefix, tail := named("a"), named("b")
	if err := os.WriteFile(prefix, full[:len(full)-8], 0o600); err != nil { // no trailer
		t.Fatal(err)
	}
	if err := os.WriteFile(tail, full[10:], 0o600); err != nil { // no header
		t.Fatal(err)
	}
	for name, detail := range map[string]string{"prefix without trailer": prefix, "tail without header": tail, "missing file": named("c"), "no detail": ""} {
		f.setPointDetail(t, detail)
		rec := f.request(http.MethodGet, path, f.token)
		if rec.Code != http.StatusNotFound || rec.Header().Get("Content-Type") == "application/gzip" {
			t.Fatalf("%s: status=%d type=%q", name, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
	if rec := f.request(http.MethodGet, path, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated download=%d", rec.Code)
	}
}

// Deleting a run removes its staging on this member and leaves other runs'.
func TestDeleteBenchmarkRemovesItsStaging(t *testing.T) {
	f := newTimelineHTTPFixture(t, true, timelineWireRecord+"\n")
	root := f.artifactRoot(t)
	mine, other := benchexec.DetailStagingPath(root, f.run.ID, 2), benchexec.DetailStagingPath(root, f.run.ID+1, 1)
	for _, path := range []string{mine, other} {
		if err := os.WriteFile(path, []byte("staged"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rec := f.request(http.MethodDelete, fmt.Sprintf("/api/v1/benchmarks/%d", f.run.ID), f.token)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete=%d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(mine); !os.IsNotExist(err) {
		t.Fatalf("the run's staging survived: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("another run's staging was removed: %v", err)
	}
}
