package api

import (
	"fmt"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// writeBenchmarkConflict refuses a conflicting create. The params carry the
// oldest run holding the new one back (queued, pending or running: the
// texts do not claim its state), the kind of overlap, how many runs it
// conflicts with and the place it would take if it queued, so the client can
// offer to queue; the English fallback stays readable for clients that do
// not. Two server-origin runs keep their own code.
//
// The conflict check reads every tenant's open runs: load origins, the
// nodes of the measured deployments and the server's executor are shared.
// When the oldest run holding the new one back is another tenant's, the
// store does not name it (RunID 0), and neither does the refusal: run_id
// and run_name are left out, the kind, count and place stay (ADR 0099
// decision 6).
func writeBenchmarkConflict(w http.ResponseWriter, loadOrigin string, conflict *store.BenchmarkConflictError) {
	first := conflict.Standing.Blockers[0]
	position := conflict.Standing.Position
	named := first.RunID != 0
	params := map[string]any{"queue_position": position}
	if named {
		params["run_id"], params["run_name"] = first.RunID, first.RunName
	}
	if conflict.SameOrigin() && loadOrigin == "server" {
		fallback := "a server benchmark of another tenant has not finished yet"
		if named {
			fallback = fmt.Sprintf("a server benchmark has not finished yet (run %d)", first.RunID)
		}
		writeProductError(w, http.StatusConflict, ErrorBenchmarkServerActive, fallback, params)
		return
	}
	params["kind"], params["count"] = first.Kind, conflict.Conflicts
	fallback := "benchmark conflicts with a run of another tenant, which has not finished"
	if named {
		fallback = fmt.Sprintf("benchmark conflicts with run %d, which has not finished", first.RunID)
	}
	writeProductError(w, http.StatusConflict, ErrorBenchmarkRunConflict, fallback, params)
}
