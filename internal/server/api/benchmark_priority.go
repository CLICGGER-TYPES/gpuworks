package api

import (
	"net/http"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// benchmarkPriorityClass checks the request priority class a run names: a
// class that exists, on a run whose requests go through the gateway (a
// managed target measured from the server), the only entry that applies
// one. Only an administrator may name one, as only an administrator binds a
// key to any class. It returns the class's name, and writes the refusal
// itself.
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
	if entry != benchexec.EntryGateway {
		writeProductError(w, http.StatusBadRequest, ErrorBenchmarkPriorityClassGateway, "a request priority class applies only to a run of a managed deployment measured from the server, whose requests go through the gateway", nil)
		return "", false
	}
	table, err := a.d.Store.PriorityClassTableContext(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return "", false
	}
	if _, ok := table.ByName(name); !ok {
		writeProductError(w, http.StatusBadRequest, messages.ErrorPriorityClassNotFound, "no request priority class is named "+name, nil)
		return "", false
	}
	return name, true
}
