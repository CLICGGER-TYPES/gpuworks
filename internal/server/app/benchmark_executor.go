package app

import (
	"log/slog"
	"net/http"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/outbound"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// newBenchmarkExecutor builds the benchmark admission and server execution,
// which run only in the leader's terms (the "benchmarks" worker).
func newBenchmarkExecutor(st *store.Store, b *bus.Bus, sync benchexec.NodeSync, box *auth.Secretbox, tokenizers benchexec.TokenizerFiles,
	materials *memberdata.Materials, ingest func(string, []proto.MetricSample), privateHosts func() []string, loopback func() string,
	gatewayCredential func(string) error, log *slog.Logger) *benchexec.Executor {
	return benchexec.New(benchexec.Deps{
		Store: st, Bus: b, NodeSync: sync, Secretbox: box, ArtifactDir: tokenizers.Dir, Tokenizers: tokenizers, Materials: materials, MetricsIngest: ingest,
		Transport: func() http.RoundTripper {
			return outbound.TransportWithPrivateHosts(func() (proto.NetworkConfig, error) { return planning.ControlPlaneNetwork(st) }, privateHosts)
		},
		LoopbackURL: loopback,
		// The gateway's own authentication, so admission refuses a stored
		// credential exactly when the gateway would.
		GatewayCredential: gatewayCredential,
		// A previous leader's term may still claim a run until it notices
		// the loss and its drain limit passes.
		Overlap: leaderTermOverlap,
		Log:     log,
	})
}
