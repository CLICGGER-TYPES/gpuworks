package api

import (
	"net/http"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
)

// benchmarkPriorityClass checks the request priority class a run names. Only
// an administrator may name one, as only an administrator binds a key to any
// class; what the run and the class must be is benchexec.CheckPriorityClass.
// It returns the class's name, and writes the refusal itself.
func (a *apiHandlers) benchmarkPriorityClass(w http.ResponseWriter, r *http.Request, name, entry string) (string, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return "", true
	}
	ceiling := auth.CeilingAdministratorRequired
	if claims, ok := a.claimsFromRequest(r); ok {
		ceiling = claims.Decide(auth.ActionPriorityClassesAssign)
	}
	if ceiling == auth.CeilingAdministratorRequired {
		// The level's refusal keeps the benchmark's own fallback text.
		writeProductError(w, http.StatusForbidden, ErrorAdministratorRequired, "only an administrator may choose a request priority class", nil)
		return "", false
	}
	if !writeCeilingRefusal(w, ceiling, auth.ActionPriorityClassesAssign) {
		return "", false
	}
	if err := benchexec.CheckPriorityClass(r.Context(), a.d.Store, name, entry); err != nil {
		writeBenchmarkErr(w, err)
		return "", false
	}
	return name, true
}
