package benchexec

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/benchrun"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/bench/loadgen"
	"gpuworks.ai/gpuworks/pkg/bench/metrics"
)

// detailKeepTimeout bounds how long publishing a server-origin detail waits
// for this member to copy it into its canonical copies and index it.
const detailKeepTimeout = 30 * time.Second

// Execute drives a claimed server-origin run until it ends or ctx does.
// Statuses, warnings and process samples are written through w, bound to the
// term's context; per-request detail goes to the artifact directory. When
// the term ends first its writes fail and nothing records an ending: the
// next term's first sweep does (ADR 0124 decision 6).
func (e *Executor) Execute(ctx context.Context, w store.BenchmarkExecutionWrites, run *store.BenchmarkRun) {
	e.execute(ctx, nil, w, run)
}

func (e *Executor) execute(ctx, termCtx context.Context, w store.BenchmarkExecutionWrites, run *store.BenchmarkRun) {
	client, own := e.httpClient(run)
	defer client.CloseIdleConnections()
	apiKey, _ := store.DecryptAIKey(e.d.Secretbox, run.APIKey)
	var detailMu sync.Mutex
	var detail *DetailWriter
	detailSeq := 0
	defer func() {
		detailMu.Lock()
		d := detail
		detailMu.Unlock()
		if d != nil {
			d.Discard()
		}
	}()
	var abandonCanceled func() bool
	if termCtx != nil {
		abandonCanceled = func() bool { return termCtx.Err() != nil }
	}
	benchrun.Execute(ctx, benchrun.Run{
		ID: run.ID, Model: run.Model, Mode: run.Mode,
		Dataset: json.RawMessage(run.Dataset), Search: json.RawMessage(run.Search), TokenizerRef: run.TokenizerRef,
		TokenizerFile: e.tokenizerFile(),
		// Only this server's own gateway is told the run, and only its
		// answer headers say which class a request ran at.
		Client:               loadgen.Client{HTTP: client, BaseURL: run.BaseURL, APIKey: apiKey, Header: RequestHeader(run.ID, run.PriorityClass, own), ObservePriorityClass: own},
		AbandonCanceledPoint: abandonCanceled,
	}, benchrun.Hooks{
		Report: func(st proto.BenchmarkStatus) {
			if st.CurrentPoint != nil && !st.CurrentPoint.Warmup && len(st.Sample) > 0 {
				e.writeSample(w, run.ID, st.PointIndex, st.Sample)
			}
			_ = w.ApplyStatus(st)
		},
		Warn: func(code string) { _ = w.AddWarning(run.ID, code) },
		Result: func(seq int, r loadgen.Result) {
			detailMu.Lock()
			defer detailMu.Unlock()
			if detailSeq != seq {
				detail, _ = NewDetailWriter(e.d.ArtifactDir, run.ID, seq, run.KeepDetail, run.DetailCapMB)
				detailSeq = seq
			}
			detail.Add(r)
		},
		DetailPath: func(seq int) string {
			detailMu.Lock()
			defer detailMu.Unlock()
			if detailSeq != seq {
				return ""
			}
			var keepCtx context.Context
			var cancel context.CancelFunc
			if termCtx != nil {
				keepCtx, cancel = context.WithTimeout(termCtx, detailKeepTimeout)
			} else {
				keepCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), detailKeepTimeout)
			}
			defer cancel()
			path, err := detail.CloseKept(keepCtx, e.d.Materials)
			if err != nil {
				e.d.Log.Warn("benchmark detail was not kept in canonical material copies", "run", run.ID, "point", seq, "err", err)
				return ""
			}
			return path
		},
	})
}

// writeSample appends one process sample of point seq to the stored curve
// and, when a metrics sink is wired, to the TSDB.
func (e *Executor) writeSample(w store.BenchmarkExecutionWrites, runID uint, seq int, raw json.RawMessage) {
	var sample metrics.ProcessSample
	if json.Unmarshal(raw, &sample) != nil {
		return
	}
	now := time.Now().UTC()
	curve := store.BenchmarkCurveSample{
		OutputTput: sample.OutputTput, TotalTput: sample.TotalTput, RequestTput: sample.RequestTput,
		TTFTP50: sample.TTFTP50, TPOTP50: sample.TPOTP50, LatencyP99: sample.LatencyP99,
	}
	if err := w.AppendCurveSample(runID, seq, now, curve); err != nil || e.d.MetricsIngest == nil {
		// A sample the term could no longer record stays out of the TSDB
		// too, so the curve and the metrics agree.
		return
	}
	labels := map[string]string{"benchmark": fmt.Sprint(runID), "point": fmt.Sprint(seq), "node": "server"}
	ms := now.UnixMilli()
	e.d.MetricsIngest("server", []proto.MetricSample{
		{Metric: "gpuworks_bench_output_tput", Labels: labels, Value: sample.OutputTput, TimeMS: ms},
		{Metric: "gpuworks_bench_total_tput", Labels: labels, Value: sample.TotalTput, TimeMS: ms},
		{Metric: "gpuworks_bench_request_tput", Labels: labels, Value: sample.RequestTput, TimeMS: ms},
		{Metric: "gpuworks_bench_ttft_p50_ms", Labels: labels, Value: sample.TTFTP50, TimeMS: ms},
		{Metric: "gpuworks_bench_tpot_p50_ms", Labels: labels, Value: sample.TPOTP50, TimeMS: ms},
		{Metric: "gpuworks_bench_latency_p99_ms", Labels: labels, Value: sample.LatencyP99, TimeMS: ms},
	})
}

// tokenizerFile is the run's TokenizerFile: nil, opening references as
// written, when no tokenizer directory is wired.
func (e *Executor) tokenizerFile() func(context.Context, string) (string, error) {
	if e.d.Tokenizers.Dir == "" {
		return nil
	}
	return e.d.Tokenizers.PathForRun
}
