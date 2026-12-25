package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A detail published from a salvaged prefix reads in the report as truncated,
// with exactly the whole records the prefix kept.
func TestReportReadsASalvagedDetailAsTruncated(t *testing.T) {
	root := t.TempDir()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	for i := range 400 {
		fmt.Fprintf(zw, `{"version":1,"run_id":5,"point_seq":2,"session_id":"session-%d","turn":1,"planned_turns":1,"attempt":1,"metrics":{"input_tokens":%d}}`+"\n", i, i)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	staged := benchexec.DetailStagingPath(root, 5, 2)
	if err := os.WriteFile(staged, buf.Bytes()[:buf.Len()/2], 0o600); err != nil {
		t.Fatal(err)
	}
	salvaged, records, err := benchexec.SalvageDetail(staged, 1<<20)
	if err != nil || salvaged == "" || records == 0 {
		t.Fatalf("salvaged %q records=%d err=%v", salvaged, records, err)
	}
	published, err := benchexec.PublishDetail(root, 5, 2, salvaged)
	if err != nil {
		t.Fatal(err)
	}
	h := &apiHandlers{d: Deps{Benchmarks: BenchmarkHooks{ArtifactDir: root}}}
	run := &store.BenchmarkRun{ID: 5, State: "done", KeepDetail: true, DetailCapMB: 1}
	rows, status, _ := h.readBenchmarkReportDetails(context.Background(), run, store.BenchmarkPoint{Seq: 2, State: "done", DetailPath: filepath.Base(published)})
	if status != "truncated" || len(rows) != records || rows[records-1].SessionID != fmt.Sprintf("session-%d", records-1) {
		t.Fatalf("read status=%q rows=%d want truncated with %d", status, len(rows), records)
	}
}
