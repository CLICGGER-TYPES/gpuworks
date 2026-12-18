package app

import "gpuworks.ai/gpuworks/internal/server/benchexec"

// benchmarkTokenizers is the tokenizer store the benchmark routes and the
// server executor share: content-named files in artifactDir, which a member
// of a control-plane cluster records itself as holding when it stores one
// and fetches from a member that holds it when it has not received it yet
// (ADR 0120 decision 2). On a single server both hooks do nothing.
func (a *App) benchmarkTokenizers(artifactDir string) benchexec.TokenizerFiles {
	return benchexec.TokenizerFiles{
		Dir:           artifactDir,
		Keep:          a.keepBenchmarkTokenizer,
		Fetch:         a.fetchBenchmarkTokenizer,
		RetryInterval: a.benchmarkTokenizerRetryInterval(),
	}
}
