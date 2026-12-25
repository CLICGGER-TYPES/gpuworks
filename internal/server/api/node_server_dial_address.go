package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// putNodeServerDialAddress changes where the server dials a node it connects
// to (server_dial): the agent never dials the server, so when the node's
// address changes the server cannot learn it and the operator states it. The
// address is "host" (the agent's listen port is added) or "host:port" (a
// port mapping in front of the agent), as when the node was added. The
// server dials the new address at once instead of waiting out the old one's
// backoff.
func (a *apiHandlers) putNodeServerDialAddress(w http.ResponseWriter, r *http.Request) {
	var req struct {
		HostAddress string `json:"host_address"`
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
	if n.ConnectMode != "server_dial" {
		writeProductError(w, http.StatusConflict, ErrorServerDialAddressNotApplicable, "the server does not dial this node: its agent dials the server", nil)
		return
	}
	host := strings.TrimSpace(req.HostAddress)
	if host == "" {
		writeProductError(w, http.StatusBadRequest, ErrorHostAddressRequired, "host_address is required for server_dial", nil)
		return
	}
	address := provision.ServerDialAddress(host, n.ServerDialListen)
	if address == "" {
		writeProductError(w, http.StatusBadRequest, ErrorHostAddressInvalid, fmt.Sprintf("invalid host_address %q", host), map[string]any{"address": host})
		return
	}
	if address != n.ServerDialAddress {
		if err := a.d.Store.SetNodeServerDialAddress(uuid, address); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeErr(w, http.StatusNotFound, err)
				return
			}
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		n.ServerDialAddress = address
	}
	if a.d.NodeSync != nil {
		a.d.NodeSync.ResetServerDialBackoff(uuid)
	}
	writeJSON(w, http.StatusOK, a.nodeView(n))
}
