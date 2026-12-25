package api

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/store"
	benchmeta "gpuworks.ai/gpuworks/pkg/bench"
	"gpuworks.ai/gpuworks/pkg/bench/loadgen"
)

// Report detail is optional and bounded independently of the complete point
// aggregates. Never follow a stored path outside the configured artifact root.
type benchmarkReportDetailBudget struct {
	bytes   int64
	records int
}

func newBenchmarkReportDetailBudget() *benchmarkReportDetailBudget {
	return &benchmarkReportDetailBudget{bytes: int64(benchmeta.MaxDetailCapMB) * 1024 * 1024, records: 10000}
}

func (a *apiHandlers) ensureBenchmarkDetail(ctx context.Context, name, target string) error {
	if _, err := os.Lstat(target); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return nil
	}
	if a.d.Benchmarks.FetchDetail == nil {
		return nil
	}
	digest, ok := benchexec.PublishedDetailDigest(name)
	if !ok {
		return nil
	}
	return a.d.Benchmarks.FetchDetail(ctx, name, digest, target)
}

func (a *apiHandlers) readBenchmarkReportDetails(ctx context.Context, run *store.BenchmarkRun, point store.BenchmarkPoint) ([]loadgen.DetailRecord, string, string) {
	rows, status, note, _ := a.readBenchmarkReportDetailsFetch(ctx, run, point, newBenchmarkReportDetailBudget())
	return rows, status, note
}

func (a *apiHandlers) readBenchmarkReportDetailsWithin(ctx context.Context, run *store.BenchmarkRun, point store.BenchmarkPoint, budget *benchmarkReportDetailBudget) ([]loadgen.DetailRecord, string, string) {
	rows, status, note, _ := a.readBenchmarkReportDetailsFetch(ctx, run, point, budget)
	return rows, status, note
}

func (a *apiHandlers) readBenchmarkReportDetailsFetch(ctx context.Context, run *store.BenchmarkRun, point store.BenchmarkPoint, budget *benchmarkReportDetailBudget) (rows []loadgen.DetailRecord, status string, note string, fetchErr error) {
	if !run.KeepDetail {
		return nil, "disabled", "Request detail retention was disabled.", nil
	}
	// A reference resolves to a name in this member's artifact directory
	// whichever member wrote it; one that does not resolve answers as no
	// reference does (ADR 0118 decisions 13 and 14).
	name, resolves := benchexec.DetailReferenceName(point.DetailPath, run.ID, point.Seq)
	if !resolves && benchmarkDetailSettled(run, point) {
		return nil, "incomplete", benchmarkDetailIncompleteNote(run), nil
	}
	if budget.bytes <= 0 || budget.records <= 0 {
		return nil, "truncated", "The shared report detail limit was reached; point aggregates remain complete.", nil
	}
	if !resolves || a.d.Benchmarks.ArtifactDir == "" {
		return nil, "unavailable", "No retained request detail is available.", nil
	}
	root, err := filepath.EvalSymlinks(a.d.Benchmarks.ArtifactDir)
	if err != nil {
		return nil, "unavailable", "The request detail directory is unavailable.", nil
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, "unavailable", "The request detail directory is unavailable.", nil
	}
	target := filepath.Join(root, name)
	if err := a.ensureBenchmarkDetail(ctx, name, target); err != nil {
		return nil, "unavailable", "The request detail file is not on this member.", err
	}
	path, err := filepath.EvalSymlinks(target)
	if err != nil {
		return nil, "unavailable", "The request detail file is unavailable.", nil
	}
	path, err = filepath.Abs(path)
	if err != nil || !strings.HasPrefix(path, root+string(os.PathSeparator)) {
		return nil, "unavailable", "The request detail path is outside the artifact directory.", nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, "unavailable", "The request detail file is unavailable.", nil
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		if benchmarkDetailSettled(run, point) {
			return nil, "incomplete", benchmarkDetailIncompleteNote(run), nil
		}
		return nil, "unavailable", "The compressed request detail is invalid.", nil
	}
	defer gz.Close()
	capMB := run.DetailCapMB
	if capMB <= 0 {
		capMB = benchmeta.DefaultDetailCapMB
	}
	if capMB > benchmeta.MaxDetailCapMB {
		capMB = benchmeta.MaxDetailCapMB
	}
	limit := min(int64(capMB)*1024*1024, budget.bytes)
	limited := &io.LimitedReader{R: gz, N: limit + 1}
	defer func() {
		budget.bytes = max(0, budget.bytes-(limit+1-limited.N))
		budget.records = max(0, budget.records-len(rows))
	}()
	scan := bufio.NewScanner(limited)
	scan.Buffer(make([]byte, 4096), 4<<20)
	for scan.Scan() {
		if ctx.Err() != nil {
			return rows, "truncated", "Reading request detail was canceled.", nil
		}
		var marker struct {
			Truncated bool `json:"truncated"`
		}
		if json.Unmarshal(scan.Bytes(), &marker) != nil {
			return rows, "truncated", "Request detail contains an invalid record.", nil
		}
		if marker.Truncated || len(rows) >= budget.records || limited.N <= 0 {
			return rows, "truncated", "Only a bounded subset of request detail was retained.", nil
		}
		var row loadgen.DetailRecord
		if json.Unmarshal(scan.Bytes(), &row) != nil {
			return rows, "truncated", "Request detail contains an invalid record.", nil
		}
		if row.Version != 1 || row.RunID != run.ID || row.PointSeq != point.Seq || row.SessionID == "" || row.Turn < 1 {
			return rows, "unavailable", "Request detail has a legacy, unsupported, or mismatched identity.", nil
		}
		rows = append(rows, row)
	}
	if scan.Err() != nil || limited.N <= 0 {
		return rows, "truncated", "Request detail is incomplete or exceeds the read limit.", nil
	}
	if tail := benchmarkLongTailDTO(point.LongTail); tail != nil && tail.Evidence != nil && tail.Evidence.Version == 1 && len(rows) != tail.Evidence.All.Attempted {
		return rows, "truncated", "The retained request count differs from the measured request count.", nil
	}
	return rows, "complete", "", nil
}

// benchmarkDetailSettled reports a point whose detail can no longer arrive:
// its run and the point itself have ended. Detail of a run still in progress
// may be on its way, and a missing file may still be replicated, so neither
// is called incomplete (ADR 0118 decision 7).
func benchmarkDetailSettled(run *store.BenchmarkRun, point store.BenchmarkPoint) bool {
	ended := run.State == "done" || run.State == "failed" || run.State == "canceled"
	return ended && point.State != "running"
}

// benchmarkDetailIncompleteNote names the cause only when the detail sink
// observed it; older records and other causes stay unknown.
func benchmarkDetailIncompleteNote(run *store.BenchmarkRun) string {
	var warnings []string
	_ = json.Unmarshal([]byte(run.Warnings), &warnings)
	for _, warning := range warnings {
		if warning == proto.BenchmarkWarningDetailPartsMissing {
			return "Request detail is incomplete: some detail parts did not reach the control-plane member that stores this point. Point aggregates are unaffected; run the evaluation again to keep per-request detail."
		}
	}
	return "Request detail is incomplete; the cause is unknown. Point aggregates are unaffected; run the evaluation again to keep per-request detail."
}
