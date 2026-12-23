package api

import (
	"net/http"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/bench/loadgen"
)

// benchmarkServerOriginOnly reports whether r's caller runs evaluations from
// the server only: a node reaches addresses of the platform's networks and
// belongs to no tenant (ADR 0136), so only the default tenant sends load, or
// probes a target, from one.
func benchmarkServerOriginOnly(r *http.Request) bool {
	return requestTenant(r) != store.DefaultTenantID
}

// benchmarkOrigin is the load origin a request asks for as its caller may
// use it: as written in the default tenant, and "server" elsewhere, where an
// origin naming a node is answered 403 and ok is false. A named instance is
// measured from its own node (benchexec.Targets), so naming one asks for
// that node. It is decided before a target or a node is read: a node that
// exists and one that does not get the same answer, and no node is called.
func benchmarkOrigin(w http.ResponseWriter, r *http.Request, origin, instanceUUID string) (string, bool) {
	if !benchmarkServerOriginOnly(r) {
		return origin, true
	}
	switch strings.TrimSpace(origin) {
	case "", "auto", "server":
		if strings.TrimSpace(instanceUUID) == "" {
			return "server", true
		}
	}
	writeProductError(w, http.StatusForbidden, ErrorBenchmarkNodeOriginNotAllowed, "this account runs evaluations from the server only, not from a node", nil)
	return "", false
}

// probeBenchmarkFromServer answers POST /benchmarks/probe for a caller whose
// origin is the server: the target's models, in the shape a node's probe
// answers them, read through the server's outbound transport.
func (a *apiHandlers) probeBenchmarkFromServer(w http.ResponseWriter, r *http.Request, target, apiKey string) {
	if strings.TrimSpace(target) == "" {
		writeProductError(w, http.StatusBadRequest, ErrorBenchmarkURLRequired, "url required", nil)
		return
	}
	normalizedURL, _ := loadgen.NormalizeBaseURL(target)
	client := &http.Client{Transport: a.outboundTransport(), Timeout: 30 * time.Second}
	defer client.CloseIdleConnections()
	endpoint := loadgen.Client{HTTP: client, BaseURL: normalizedURL}
	endpoint.APIKey = apiKey
	models, err := endpoint.Models(r.Context())
	if err != nil {
		writeBenchmarkProbeError(w, err, normalizedURL)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Data []loadgen.Model `json:"data"`
	}{append([]loadgen.Model{}, models...)})
}
