package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// nodeServerURLEditable says the node keeps a server address an
// administrator may change: one given at enrollment for an agent that dials
// the server. A node the server dials keeps none (ADR 0051), and a
// Kubernetes or Slurm node enrolls itself without one: it is never
// reinstalled on its host, so no host install command may appear for it.
func nodeServerURLEditable(n *store.Node) bool {
	return n.ConnectMode != "server_dial" && strings.TrimSpace(n.ServerURL) != ""
}

// fillNodeAgentServerURL sets, on each node whose server address can change,
// the address its agent reports dialing right now when that differs from the
// recorded one, for an administrator to adopt. The server never adopts it on
// its own: anyone holding the node's token could report any address, and the
// recorded one drives SSH recovery and the reinstall command.
func (a *apiHandlers) fillNodeAgentServerURL(out []dto.Node) {
	if a.d.NodeRuntime == nil {
		return
	}
	for i := range out {
		if !out[i].ServerURLEditable {
			continue
		}
		dialed := a.d.NodeRuntime.DialedServerURL(out[i].UUID)
		if dialed != "" && dialed != strings.TrimRight(out[i].ServerURL, "/") {
			out[i].AgentServerURL = dialed
		}
	}
}

// putNodeServerURL changes the server address recorded for a node whose
// agent dials the server: what the console shows, SSH recovery reinstalls
// with, and the reinstall command names. It changes nothing on the node; the
// agent keeps the address in its own configuration file.
func (a *apiHandlers) putNodeServerURL(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ServerURL string `json:"server_url"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	uuid := chi.URLParam(r, "uuid")
	n, err := a.d.Store.NodeWithGPUs(uuid)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if !nodeServerURLEditable(n) {
		writeProductError(w, http.StatusConflict, ErrorServerURLNotApplicable, "this node keeps no server address: the server dials it, or it enrolled itself", nil)
		return
	}
	serverURL, err := provision.NormalizeInstallServerURL(req.ServerURL)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if serverURL != n.ServerURL {
		if err := a.d.Store.SetNodeServerURL(uuid, serverURL); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeErr(w, http.StatusNotFound, err)
				return
			}
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		n.ServerURL = serverURL
	}
	views := []dto.Node{a.nodeView(n)}
	a.fillNodeAgentServerURL(views)
	writeJSON(w, http.StatusOK, views[0])
}
