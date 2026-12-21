package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/version"
)

// healthCountWait bounds the node count /healthz reads. The probe reports a
// live process; a database that stalls must not keep it, or a drain that
// waits on it, from finishing.
var healthCountWait = time.Second

// healthNotReadyCountWait caps the node count read on /api/v1/healthz when the
// member already reports business_ready=false, so a minority member answers
// promptly with its member diagnostics instead of waiting a full second on an
// unreachable quorum (GWKS-963).
var healthNotReadyCountWait = 250 * time.Millisecond

func (a *apiHandlers) health(w http.ResponseWriter, r *http.Request) {
	nodes, sessions, counted := a.healthCounts(r)
	if !counted {
		// No count is better than a false one: the answer is liveness alone,
		// as a control-plane member whose business is closed gives it.
		WriteLiveness(w)
		return
	}
	writeJSON(w, http.StatusOK, dto.Health{Liveness: Liveness(), Nodes: nodes, Sessions: sessions})
}

// managementHealth is the authenticated /api/v1/healthz: the public health
// and, on a control-plane cluster member, the member's own answers, built
// here from their values so the answer is the same however it is encoded.
func (a *apiHandlers) managementHealth(w http.ResponseWriter, r *http.Request) {
	if a.d.Health.MemberAnswers == nil {
		a.health(w, r)
		return
	}
	health := dto.MemberHealth{Liveness: Liveness(), MemberAnswers: a.d.Health.MemberAnswers(r.Context())}
	countWait := healthCountWait
	if !health.BusinessReady {
		countWait = min(countWait, healthNotReadyCountWait)
	}
	if nodes, sessions, counted := a.healthCountsWithin(r, countWait); counted {
		health.Nodes, health.Sessions = &nodes, &sessions
	}
	// The answers change with the member's state; no cache may keep them.
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, health)
}

// healthCounts reads the node count, bounded by healthCountWait and the
// request, and the agent connections; counted is false when the nodes could
// not be counted.
func (a *apiHandlers) healthCounts(r *http.Request) (nodes, sessions int, counted bool) {
	return a.healthCountsWithin(r, healthCountWait)
}

func (a *apiHandlers) healthCountsWithin(r *http.Request, limit time.Duration) (nodes, sessions int, counted bool) {
	ctx, cancel := context.WithTimeout(r.Context(), limit)
	defer cancel()
	ctx = rpccontext.WithAdmissionWait(ctx, limit)
	nodes, err := a.d.Store.CountNodesContext(ctx)
	if err != nil {
		return 0, 0, false
	}
	if a.d.Health.SessionCount != nil {
		sessions = a.d.Health.SessionCount()
	}
	return nodes, sessions, true
}

// Liveness is what /healthz says of a live process whatever the state of its
// business: status ok, and the build's version and edition.
func Liveness() dto.Liveness {
	return dto.Liveness{Status: "ok", Version: version.Version, Edition: version.Edition}
}

// WriteLiveness answers /healthz with Liveness alone, for a handler in front
// of the router while the business service is closed (a control-plane
// member's business gate).
func WriteLiveness(w http.ResponseWriter) { writeJSON(w, http.StatusOK, Liveness()) }

func (a *apiHandlers) createNode(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name             string `json:"name"`
		ConnectMode      string `json:"connect_mode"`
		ServerDialListen string `json:"server_dial_listen"`
		// HostAddress is where the server reaches the host for server_dial.
		HostAddress string `json:"host_address"`
		ServerURL   string `json:"server_url"`
	}
	if !decodeJSONBodyAs(w, r, &req, jsonBody{Optional: true}) {
		return
	}
	if !validateNodeName(w, req.Name) {
		return
	}
	serverDialListen := strings.TrimSpace(req.ServerDialListen)
	if serverDialListen == "" {
		serverDialListen = provision.DefaultServerDialListen
	}
	var serverDialAddress string
	if req.ConnectMode == "server_dial" {
		if err := validServerDialListen(serverDialListen); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if strings.TrimSpace(req.HostAddress) == "" {
			writeProductError(w, http.StatusBadRequest, ErrorHostAddressRequired, "host_address is required for server_dial", nil)
			return
		}
		serverDialAddress = provision.ServerDialAddress(req.HostAddress, serverDialListen)
		if serverDialAddress == "" {
			writeProductError(w, http.StatusBadRequest, ErrorHostAddressInvalid, fmt.Sprintf("invalid host_address %q", req.HostAddress), map[string]any{"address": req.HostAddress})
			return
		}
	}
	// The address the agent will dial is the caller's to give (the console
	// sends the one its browser uses); the server does not guess its own.
	// An agent the server dials has none.
	serverURL, serverURLErr := installServerURL(req.ServerURL, req.ConnectMode)
	if serverURLErr != nil {
		writeErr(w, http.StatusBadRequest, serverURLErr)
		return
	}
	n, token, err := a.d.Store.CreateNodePending(req.Name, req.ConnectMode)
	if writeNodeEnrollmentRefused(w, err) {
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if err := a.d.Store.SetNodeServerURL(n.UUID, serverURL); err != nil {
		_ = a.d.Store.DeleteNode(n.UUID)
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if err := a.d.Store.SetNodeServerDialListen(n.UUID, serverDialListen); err != nil {
		_ = a.d.Store.DeleteNode(n.UUID)
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	n.ServerDialListen = serverDialListen
	n.ServerURL = strings.TrimRight(serverURL, "/")
	cmd := provision.InstallCommand(serverURL, token, req.ConnectMode, serverDialListen)
	if req.ConnectMode == "server_dial" {
		if err := a.d.Store.SetNodeServerDialAddress(n.UUID, serverDialAddress); err != nil {
			_ = a.d.Store.DeleteNode(n.UUID)
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		n.ServerDialAddress = serverDialAddress
	}
	writeJSON(w, http.StatusCreated, map[string]any{"node": a.nodeView(n), "token": token, "install_command": cmd, "server_url": serverURL, "server_dial_address": n.ServerDialAddress})
}

// installServerURL is the server address an install records for the agent
// to dial: none for an agent the server dials (server_dial), which never
// contacts the server, whatever the caller sent; otherwise the caller's,
// required and validated (normalizeInstallServerURL).
func installServerURL(raw, connectMode string) (string, error) {
	if connectMode == "server_dial" {
		return "", nil
	}
	return normalizeInstallServerURL(raw)
}

// validServerDialListen rejects a listen address a server_dial agent cannot
// listen on before anything is created for it.
func validServerDialListen(listen string) error {
	if provision.ValidServerDialListen(listen) {
		return nil
	}
	return productError(ErrorServerDialListenInvalid, fmt.Sprintf("invalid server_dial_listen %q: use host:port or :port", listen), map[string]any{"address": listen})
}

// validCloudInstallDir accepts the install directory of a cloud install: an
// absolute path other than /, or "" for the default. Some providers hand it
// to install.sh on the instance, where nobody expands "~" for the server to
// record where the agent went.
func validCloudInstallDir(dir string) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil
	}
	if strings.HasPrefix(dir, "/") && strings.TrimRight(dir, "/") != "" && !strings.ContainsAny(dir, "\x00\n\r") {
		return nil
	}
	return productError(ErrorInstallDirInvalid, fmt.Sprintf("invalid install_dir %q: use an absolute path other than /", dir), map[string]any{"dir": dir})
}

// normalizeInstallServerURL validates and canonicalizes the control-plane base
// URL before it is persisted or embedded in a shell command. Query strings,
// fragments, and userinfo are not meaningful for the bootstrap endpoint and
// make accidental command/URL composition harder to reason about.
func normalizeInstallServerURL(raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return "", productError(ErrorServerURLRequired, "server_url is required: the address the agent dials", nil)
	}
	invalid := func(reason string) error {
		return productError(ErrorServerURLInvalid, "server_url "+reason, map[string]any{"url": raw})
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", invalid("must be an absolute http(s) URL")
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return "", invalid("must use http:// or https://")
	}
	if u.User != nil {
		return "", invalid("must not contain userinfo")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", invalid("must not contain a query or fragment")
	}
	return raw, nil
}

func (a *apiHandlers) listRejects(w http.ResponseWriter, r *http.Request) {
	var items []dto.AgentReject
	if a.d.RecentRejects != nil {
		items = a.d.RecentRejects()
	}
	writeJSON(w, http.StatusOK, dto.AgentRejectList{
		List:        dto.NewList(items),
		MemoryScope: a.memoryScope(),
	})
}

func (a *apiHandlers) listUpgradeErrors(w http.ResponseWriter, r *http.Request) {
	if a.d.AgentUpgrades.Errors == nil {
		writeJSON(w, http.StatusOK, map[string]string{})
		return
	}
	writeJSON(w, http.StatusOK, a.d.AgentUpgrades.Errors())
}

func (a *apiHandlers) getNode(w http.ResponseWriter, r *http.Request) {
	uuid := chi.URLParam(r, "uuid")
	n, err := a.d.Store.NodeWithGPUs(uuid)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	// The node's token is the agent's identity, and its install command
	// carries it: they go only to whoever is offered nodes.access, the
	// action that hands them out (offersCredential), not to a narrower token.
	view := a.nodeView(n)
	if a.offersCredential(r, auth.ActionNodesAccess) {
		view = a.nodeViewWithToken(n)
	}
	views := []dto.Node{view}
	a.fillResolvedNodeFields([]store.Node{*n}, views, nil)
	a.fillNodeGPUIsolation(views)
	a.fillNodeUCXNetlinkHang(views)
	a.fillNodeAgentServerURL(views)
	a.fillNodeContainerResourceLimits(views)
	a.fillNodeSleepOrderGen(views)
	writeJSON(w, http.StatusOK, views[0])
}

// nodeDoctorTimeout is how long the doctor RPC is waited for. The ordinary
// 30-second RPC budget is too short for it: doctor runs CUDA and multi-GPU
// checks, and on a host whose driver answers slowly (a card that failed to
// initialize holds every client on the driver lock) its GPU queries alone can
// take tens of seconds. The agent bounds its own run below this (see
// doctorBudget in internal/agent/app), so a slow host returns a report rather
// than a timeout.
const nodeDoctorTimeout = 2 * time.Minute

func (a *apiHandlers) nodeDoctor(w http.ResponseWriter, r *http.Request) {
	if a.d.NodeDoctor != nil {
		claims, ok := a.claimsFromRequest(r)
		out, err := a.d.NodeDoctor.Diagnose(r.Context(), chi.URLParam(r, "uuid"), ok && claims.May(auth.ActionNodesAccess))
		if err != nil {
			status := http.StatusConflict
			if errors.Is(err, store.ErrNotFound) {
				status = http.StatusNotFound
			}
			if errors.Is(err, diagnostics.ErrDoctorResponse) {
				status = http.StatusBadGateway
			}
			writeErr(w, status, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
		return
	}

	if a.d.CallNode == nil {
		writeUnavailable(w, ErrorNodeRPCUnavailable, "node RPC is not configured", nil)
		return
	}
	uuid := chi.URLParam(r, "uuid")
	ctx, cancel := rpccontext.WithTimeout(r.Context(), nodeDoctorTimeout)
	defer cancel()
	raw, err := a.d.CallNode(ctx, uuid, proto.RPCNodeDoctor, map[string]any{})
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	// Normalize Agent results without losing hardware details or legacy text.
	var out proto.DoctorReport
	if err := json.Unmarshal(raw, &out); err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, diagnostics.AgentDoctorReport(out))
}

func (a *apiHandlers) updateNodeRuntime(w http.ResponseWriter, r *http.Request) {
	if a.d.CallNode == nil {
		writeUnavailable(w, ErrorNodeRPCUnavailable, "node RPC is not configured", nil)
		return
	}
	uuid := chi.URLParam(r, "uuid")
	var req struct {
		Runtime string `json:"runtime"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	preference := strings.ToLower(strings.TrimSpace(req.Runtime))
	if strings.TrimSpace(req.Runtime) == "" || !proto.ValidRuntimePreference(preference) {
		writeProductError(w, http.StatusBadRequest, ErrorNodeRuntimeInvalid, "runtime must be auto, docker, nerdctl, or udocker (runveil)", nil)
		return
	}
	// A Kubernetes node runs its instances as pods of its cluster: there is
	// no runtime to pick (the node DTO offers no runtime_choices).
	if node, err := a.d.Store.NodeByUUID(uuid); err == nil && node.KubeClusterID != 0 {
		writeProductError(w, http.StatusConflict, ErrorNodeRuntimeKube, "a Kubernetes node's runtime is its cluster's", nil)
		return
	}
	raw, err := a.d.CallNode(r.Context(), uuid, proto.RPCNodeSetRuntime, map[string]string{"runtime": preference})
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	var result map[string]string
	if err := json.Unmarshal(raw, &result); err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	n, err := a.d.Store.NodeWithGPUs(uuid)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if err := a.d.Store.SetNodeRuntimePreference(uuid, preference); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// The agent status heartbeat is authoritative and will update the stored
	// runtime shortly; return an immediate view for the selector.
	n.RuntimeDriver = result["runtime"]
	n.RuntimePreference = preference
	writeJSON(w, http.StatusOK, a.nodeView(n))
}

func (a *apiHandlers) upgradeNode(w http.ResponseWriter, r *http.Request) {
	if a.d.AgentUpgrades.Service != nil {
		run, err := a.d.AgentUpgrades.Service.UpgradeNode(r.Context(), chi.URLParam(r, "uuid"), a.agentUpgradeActor(r))
		if err != nil {
			writeAgentUpgradeError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"status": "upgrading", "run_id": run.ID})
		return
	}
	if a.d.CallNode == nil {
		writeUnavailable(w, ErrorNodeRPCUnavailable, "node RPC is not configured", nil)
		return
	}
	uuid := chi.URLParam(r, "uuid")
	if a.d.Online != nil && !a.d.Online(uuid) {
		if a.nodeSessionReconnecting(uuid) {
			writeErr(w, http.StatusServiceUnavailable, messages.NodeSessionReconnectingRefusal(uuid))
			return
		}
		writeProductError(w, http.StatusConflict, ErrorNodeOffline, "node is offline", nil)
		return
	}
	if a.d.NodeStreams != nil && a.d.Store != nil {
		node, err := a.d.Store.NodeByUUID(uuid)
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		pushed, err := a.d.NodeStreams.UpgradeAgent(uuid, node.OS, node.Arch)
		if err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		if pushed {
			writeJSON(w, http.StatusAccepted, map[string]string{"status": "upgrading"})
			return
		}
	}
	raw, err := a.d.CallNode(r.Context(), uuid, proto.RPCAgentUpgrade, map[string]any{})
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	var result any
	if len(raw) > 0 && json.Unmarshal(raw, &result) == nil {
		writeJSON(w, http.StatusAccepted, map[string]any{"status": "upgrading", "result": result})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "upgrading"})
}

// nodeSessionReconnecting reports whether nodeUUID has no live session on this
// member right now but is still recorded online in the store within the
// leader-takeover / reconnect grace window.
func (a *apiHandlers) nodeSessionReconnecting(nodeUUID string) bool {
	rc, ok := a.d.NodeRuntime.(interface{ SessionReconnecting(string) bool })
	return ok && rc.SessionReconnecting(nodeUUID)
}

func (a *apiHandlers) renameNode(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name *string `json:"name"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.Name == nil {
		writeFieldInvalid(w, "name", "is required")
		return
	}
	if !validateNodeName(w, *req.Name) {
		return
	}
	n, err := a.d.Store.RenameNode(chi.URLParam(r, "uuid"), *req.Name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	// Renaming is available to every management user.  A node token is a
	// credential, so do not include it in this ordinary mutation response;
	// token material is only returned by the admin-only regenerate endpoint (or
	// an admin node detail request).
	writeJSON(w, http.StatusOK, a.nodeView(n))
}

func (a *apiHandlers) regenerateNodeToken(w http.ResponseWriter, r *http.Request) {
	n, token, err := a.d.Store.RegenerateNodeToken(chi.URLParam(r, "uuid"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if a.d.KickNode != nil {
		a.d.KickNode(chi.URLParam(r, "uuid"))
	}
	writeJSON(w, http.StatusOK, map[string]any{"node": a.nodeViewWithToken(n), "token": token})
}
