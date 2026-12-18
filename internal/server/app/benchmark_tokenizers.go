package app

import (
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// benchmarkTokenizers is the tokenizer store the benchmark routes and the
// server executor share: content-named files in artifactDir, which a member
// of a control-plane cluster keeps through memberdata.Materials when it
// stores one and fetches from a member that holds it when it has not
// received it yet (ADR 0120 decision 2, ADR 0148 decision 4). On a single
// server both hooks do nothing.
func (a *App) benchmarkTokenizers(artifactDir string, materials *memberdata.Materials) benchexec.TokenizerFiles {
	return benchexec.TokenizerFiles{
		Dir:           artifactDir,
		Keep:          benchmarkTokenizerKeeper(materials),
		Fetch:         a.fetchBenchmarkTokenizer,
		RetryInterval: a.benchmarkTokenizerRetryInterval(),
	}
}
