package benchexec

import (
	"fmt"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ConflictPolicy reads what a create asks for when the new run
// conflicts with a run not yet finished (ADR 0124 decision 2). No policy is
// refuse, as before the queue; allow_conflict is start. Naming both with
// different meanings is refused rather than guessed.
func ConflictPolicy(policy string, allowConflict bool) (store.BenchmarkConflictPolicy, error) {
	p := store.BenchmarkConflictPolicy(policy)
	switch {
	case policy == "" && allowConflict:
		return store.BenchmarkConflictStart, nil
	case policy == "":
		return store.BenchmarkConflictRefuse, nil
	case !p.Valid():
		return "", InvalidParameter("conflict_policy", fmt.Sprintf("unknown conflict_policy %q", policy))
	case allowConflict && p != store.BenchmarkConflictStart:
		return "", invalid(productError(messages.ErrorBenchmarkConflictPolicyAmbiguous, "allow_conflict and conflict_policy ask for different things", map[string]any{"conflict_policy": policy}))
	}
	return p, nil
}
