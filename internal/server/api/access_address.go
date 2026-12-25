package api

import (
	"context"
	"net"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster"
)

func (a *apiHandlers) accessAddressRoutes(r chi.Router) {
	r.Get("/access-address", a.getAccessAddress)
	r.Post("/access-address/check", a.checkAccessAddress)
	r.Put("/access-address", a.putAccessAddress)
	r.Delete("/access-address", a.deleteAccessAddress)
	r.Post("/access-address/retry", a.retryAccessAddress)
}

// AccessAddressManager is an optional interface implemented by ServerSettings
// (wired by app) that handles access-address checks, persistence, convergence
// status, batch retries, and GET /api/v1/entry-proof (ADR 0153).
type AccessAddressManager interface {
	AccessAddressStatus(ctx context.Context) (dto.AccessAddressStatus, error)
	CheckAccessAddress(ctx context.Context, rawURL string) dto.AccessAddressCheck
	SaveAccessAddress(ctx context.Context, rawURL, actor string) (dto.AccessAddressSaveResponse, bool, error)
	ClearAccessAddress(ctx context.Context, actor string) error
	RetryAccessAddressReverted(ctx context.Context, req dto.AccessAddressRetryRequest, actor string) (dto.AccessAddressRetryResponse, error)
	ServeEntryProof(w http.ResponseWriter, r *http.Request)
}

// SlurmMemoryProvider is an optional interface implemented by ServerSettings
// so app and api share one slurmcluster.Memory instance (for one-time setup
// codes and SetupRan/Reached recording during cloud Slurm auto-reapply).
type SlurmMemoryProvider interface {
	SlurmMemory() *slurmcluster.Memory
}

func (a *apiHandlers) resolveSlurmMemory() *slurmcluster.Memory {
	if p, ok := a.serverSettings().(SlurmMemoryProvider); ok && p.SlurmMemory() != nil {
		return p.SlurmMemory()
	}
	return slurmcluster.New()
}

// AccessAddressNodeStatesProvider is an optional interface implemented by
// ServerSettings supplying each node UUID's server-derived access-address
// convergence state for GET /api/v1/nodes?access_address=... filtering.
type AccessAddressNodeStatesProvider interface {
	NodeAccessAddressStates() map[string]string
}

func (a *apiHandlers) nodeAccessAddressStates() map[string]string {
	if p, ok := a.serverSettings().(AccessAddressNodeStatesProvider); ok {
		return p.NodeAccessAddressStates()
	}
	return nil
}

var validAccessAddressNodeStates = []string{
	proto.AccessAddressNodeConverged,
	proto.AccessAddressNodeSwitching,
	proto.AccessAddressNodeProbeFailed,
	proto.AccessAddressNodeReverted,
	proto.AccessAddressNodeNotPersistable,
	proto.AccessAddressNodeEntryReapply,
	proto.AccessAddressNodeOffline,
	proto.AccessAddressNodeAgentUpgradeNeeded,
	proto.AccessAddressNodeDowngradeRefused,
	proto.AccessAddressNodeNotApplicable,
	proto.AccessAddressNodeStranded,
}

func parseAccessAddressFilter(r *http.Request) ([]string, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("access_address"))
	if raw == "" {
		return nil, nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		v := strings.TrimSpace(part)
		if v == "" {
			continue
		}
		valid := false
		for _, allowed := range validAccessAddressNodeStates {
			if v == allowed {
				valid = true
				break
			}
		}
		if !valid {
			return nil, listFilterError("access_address", v)
		}
		out = append(out, v)
	}
	return out, nil
}

func (a *apiHandlers) accessAddressManager() (AccessAddressManager, bool) {
	mgr, ok := a.serverSettings().(AccessAddressManager)
	return mgr, ok
}

// entryProof answers GET /api/v1/entry-proof?nonce=<hex> on a single server
// (cluster members answer it directly in memberForward before forwarding).
func (a *apiHandlers) entryProof(w http.ResponseWriter, r *http.Request) {
	if mgr, ok := a.accessAddressManager(); ok {
		mgr.ServeEntryProof(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	nonce := r.URL.Query().Get("nonce")
	if !validEntryProofNonce(nonce) {
		writeProductError(w, http.StatusBadRequest, messages.ErrorEntryProofNonceInvalid, "nonce must be 16 to 64 hexadecimal characters", nil)
		return
	}
	writeUnavailable(w, messages.ErrorServiceUnavailable, "entry-proof responder is not configured", nil)
}

func validEntryProofNonce(s string) bool {
	if len(s) < 16 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func (a *apiHandlers) getAccessAddress(w http.ResponseWriter, r *http.Request) {
	if mgr, ok := a.accessAddressManager(); ok {
		status, err := mgr.AccessAddressStatus(r.Context())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		if status.Convergence.Buckets == nil {
			status.Convergence.Buckets = []dto.AccessAddressConvergenceBucket{}
		}
		if status.Entries == nil {
			status.Entries = []dto.AccessAddressEntry{}
		}
		writeJSON(w, http.StatusOK, status)
		return
	}
	saved := ""
	if a.d.Store != nil {
		saved = a.d.Store.AccessAddress()
	}
	writeJSON(w, http.StatusOK, dto.AccessAddressStatus{
		URL:         saved,
		Convergence: dto.AccessAddressConvergence{Buckets: []dto.AccessAddressConvergenceBucket{}},
		Entries:     []dto.AccessAddressEntry{},
	})
}

func (a *apiHandlers) checkAccessAddress(w http.ResponseWriter, r *http.Request) {
	var req dto.AccessAddressRequest
	if !decodeJSONBodyAs(w, r, &req, jsonBody{Limit: 16 << 10, Invalid: func(w http.ResponseWriter, _ error) {
		writeProductError(w, http.StatusBadRequest, messages.ErrorAccessAddressInvalid, "provide a valid http(s) access address URL", map[string]any{"field": "url", "reason": "invalid_json"})
	}}) {
		return
	}
	if strings.TrimSpace(req.URL) == "" {
		writeProductError(w, http.StatusBadRequest, messages.ErrorAccessAddressInvalid, "access address URL is required", map[string]any{"field": "url", "reason": "empty"})
		return
	}
	mgr, ok := a.accessAddressManager()
	if !ok {
		writeUnavailable(w, messages.ErrorServiceUnavailable, "access address checker is not configured", nil)
		return
	}
	res := mgr.CheckAccessAddress(r.Context(), req.URL)
	if res.Items == nil {
		res.Items = []dto.AccessAddressCheckItem{}
	}
	writeJSON(w, http.StatusOK, res)
}

func (a *apiHandlers) putAccessAddress(w http.ResponseWriter, r *http.Request) {
	var req dto.AccessAddressRequest
	if !decodeJSONBodyAs(w, r, &req, jsonBody{Limit: 16 << 10, Invalid: func(w http.ResponseWriter, _ error) {
		writeProductError(w, http.StatusBadRequest, messages.ErrorAccessAddressInvalid, "provide a valid http(s) access address URL", map[string]any{"field": "url", "reason": "invalid_json"})
	}}) {
		return
	}
	if strings.TrimSpace(req.URL) == "" {
		writeProductError(w, http.StatusBadRequest, messages.ErrorAccessAddressInvalid, "access address URL is required", map[string]any{"field": "url", "reason": "empty"})
		return
	}
	mgr, ok := a.accessAddressManager()
	if !ok {
		writeUnavailable(w, messages.ErrorServiceUnavailable, "access address service is not configured", nil)
		return
	}
	actor := a.requestActor(r)
	saved, passed, err := mgr.SaveAccessAddress(r.Context(), req.URL, actor)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if !passed {
		if saved.Check.Items == nil {
			saved.Check.Items = []dto.AccessAddressCheckItem{}
		}
		code, params, msg := firstFailedCheck(saved.Check.Items)
		writeErrWith(w, http.StatusConflict, productError(code, msg, params), map[string]any{"check": saved.Check})
		return
	}
	if saved.Check.Items == nil {
		saved.Check.Items = []dto.AccessAddressCheckItem{}
	}
	writeJSON(w, http.StatusOK, saved)
}

func (a *apiHandlers) deleteAccessAddress(w http.ResponseWriter, r *http.Request) {
	mgr, ok := a.accessAddressManager()
	if ok {
		if err := mgr.ClearAccessAddress(r.Context(), a.requestActor(r)); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if a.d.Store != nil {
		if err := a.d.Store.ClearAccessAddress(r.Context()); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *apiHandlers) retryAccessAddress(w http.ResponseWriter, r *http.Request) {
	var req dto.AccessAddressRetryRequest
	if !decodeJSONBodyAs(w, r, &req, jsonBody{Limit: 64 << 10, Invalid: func(w http.ResponseWriter, _ error) {
		writeProductError(w, http.StatusBadRequest, messages.ErrorAccessAddressInvalid, "invalid retry request", map[string]any{"field": "body", "reason": "invalid_json"})
	}}) {
		return
	}
	if len(req.NodeUUIDs) == 0 && req.Filter != "reverted" {
		writeProductError(w, http.StatusBadRequest, messages.ErrorAccessAddressInvalid, "provide node_uuids or filter=\"reverted\"", map[string]any{"field": "filter", "reason": "missing_scope"})
		return
	}
	mgr, ok := a.accessAddressManager()
	if !ok {
		writeJSON(w, http.StatusOK, dto.AccessAddressRetryResponse{Items: []dto.AccessAddressRetryItem{}})
		return
	}
	resp, err := mgr.RetryAccessAddressReverted(r.Context(), req, a.requestActor(r))
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	if resp.Items == nil {
		resp.Items = []dto.AccessAddressRetryItem{}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *apiHandlers) requestActor(r *http.Request) string {
	if claims, ok := a.claimsFromRequest(r); ok && claims.Username != "" {
		return claims.Username
	}
	return "admin"
}

func firstFailedCheck(items []dto.AccessAddressCheckItem) (string, map[string]any, string) {
	for _, it := range items {
		if it.Status == "fail" && it.Code != "" {
			msg := it.Message
			if msg == "" {
				msg = "access address check failed"
			}
			return it.Code, checkParamsMap(it.Params), msg
		}
	}
	return messages.ErrorAccessAddressInvalid, nil, "access address check failed"
}

func checkParamsMap(p *dto.AccessAddressCheckParams) map[string]any {
	if p == nil {
		return nil
	}
	out := map[string]any{}
	if p.Field != "" {
		out["field"] = p.Field
	}
	if p.Reason != "" {
		out["reason"] = p.Reason
	}
	if p.Host != "" {
		out["host"] = p.Host
	}
	if p.Member != "" {
		out["member"] = p.Member
	}
	if len(p.Members) > 0 {
		out["members"] = p.Members
	}
	if p.Status != 0 {
		out["status"] = p.Status
	}
	if p.Refusal != "" {
		out["refusal"] = p.Refusal
	}
	if p.Count != 0 {
		out["count"] = p.Count
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// defaultAddresses computes the server's prefill addresses by listener
// function when access_address is set (ADR 0153 decision 7).
func (a *apiHandlers) defaultAddresses() *dto.DefaultAddresses {
	if a.d.Store == nil {
		return nil
	}
	saved := a.d.Store.AccessAddress()
	if saved == "" {
		return nil
	}
	listen := a.serverSettings().Listen()
	sameConsole, sameGateway := functionsShareAgentListener(listen)
	out := &dto.DefaultAddresses{Agent: saved}
	if sameConsole {
		out.Console = saved
	}
	if sameGateway {
		out.Gateway = saved
	}
	return out
}

// functionsShareAgentListener reports whether console and gateway are served
// on the same non-loopback listener as agent. When no explicit bindings are
// configured (default single-port server), all three functions share the same
// listener.
func functionsShareAgentListener(listen dto.ServerListen) (sameConsole, sameGateway bool) {
	if len(listen.Running) == 0 && len(listen.Console) == 0 && len(listen.Agent) == 0 && len(listen.Gateway) == 0 {
		return true, true
	}
	var nonLoopback []dto.ServerBinding
	for _, b := range listen.Running {
		host, _, err := net.SplitHostPort(b.Addr)
		if err == nil {
			if ip := net.ParseIP(host); ip != nil && (ip.Equal(net.IPv4(127, 0, 0, 1)) || ip.Equal(net.IPv6loopback)) {
				continue
			}
		}
		nonLoopback = append(nonLoopback, b)
	}
	if len(nonLoopback) > 0 {
		for _, b := range nonLoopback {
			if !hasFunction(b.Functions, "agent") {
				continue
			}
			if hasFunction(b.Functions, "console") {
				sameConsole = true
			}
			if hasFunction(b.Functions, "gateway") {
				sameGateway = true
			}
		}
		return sameConsole, sameGateway
	}
	agentAddrs := listen.Agent
	if len(agentAddrs) == 0 {
		agentAddrs = listen.Console
	}
	gatewayAddrs := listen.Gateway
	if len(gatewayAddrs) == 0 {
		gatewayAddrs = listen.Console
	}
	agentSet := map[string]bool{}
	for _, addr := range agentAddrs {
		agentSet[strings.TrimSpace(addr)] = true
	}
	for _, addr := range listen.Console {
		if agentSet[strings.TrimSpace(addr)] {
			sameConsole = true
			break
		}
	}
	for _, addr := range gatewayAddrs {
		if agentSet[strings.TrimSpace(addr)] {
			sameGateway = true
			break
		}
	}
	return sameConsole, sameGateway
}

func hasFunction(fns []string, target string) bool {
	for _, fn := range fns {
		if fn == target {
			return true
		}
	}
	return false
}
