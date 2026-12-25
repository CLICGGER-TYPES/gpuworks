package api

import (
	"context"
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// serverBenchmarks is the server-side executor as the app builds it, over
// these handlers' dependencies.
func (a *apiHandlers) serverBenchmarks() *benchexec.Executor {
	tokenizers := a.d.Benchmarks.Tokenizers
	tokenizers.Dir = a.d.Benchmarks.ArtifactDir
	return benchexec.New(benchexec.Deps{
		Store: a.d.Store, Bus: a.d.Bus, NodeSync: a.d.NodeSync, Secretbox: a.d.AISecretbox,
		ArtifactDir: a.d.Benchmarks.ArtifactDir, Tokenizers: tokenizers,
		Transport:   func() http.RoundTripper { return a.outboundTransport() },
		LoopbackURL: a.serverSettings().LoopbackURL,
	})
}

// runServerBenchmark executes run to its end the way a leader term does,
// after claiming it when it is still pending.
func (a *apiHandlers) runServerBenchmark(ctx context.Context, run *store.BenchmarkRun) {
	writes := a.d.Store.BenchmarkExecutionWrites(ctx)
	if run.State == "pending" {
		_, _ = writes.Claim(run.ID)
	}
	a.serverBenchmarks().Execute(ctx, writes, run)
}

// withBenchmarkTerm runs a leader term of the executor over d for the rest
// of the test, as the app does on the leader, and hands the handlers its
// cancel. d.Bus must be the bus the store publishes on, or the term only
// sees new runs on its periodic round.
func withBenchmarkTerm(t *testing.T, d Deps) Deps {
	t.Helper()
	exec := (&apiHandlers{d: d}).serverBenchmarks()
	d.Benchmarks.Executions = exec
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { exec.RunTerm(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return d
}

// benchmarkSnapshotOf takes a target snapshot the way a create does.
func benchmarkSnapshotOf(a *apiHandlers, targetKind, entry, baseURL, model, loadOrigin string, numGPUs int, dep *store.Deployment, leader *store.Instance, instances []store.Instance) (string, error) {
	return benchexec.TargetSnapshot(a.d.Store, benchexec.SnapshotInput{TargetKind: targetKind, Entry: entry, BaseURL: baseURL, Model: model, LoadOrigin: loadOrigin, NumGPUs: numGPUs, Deployment: dep, Leader: leader, Instances: instances})
}
