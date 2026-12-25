package api

import (
	"context"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type nodeDeleteResponse struct {
	Status           string `json:"status"`
	AgentUninstalled bool   `json:"agent_uninstalled"`
}

// deleteNode answers DELETE /nodes/{uuid} (deployment.NodeDeleter).
func (a *apiHandlers) deleteNode(w http.ResponseWriter, r *http.Request) {
	force := false
	if values, present := r.URL.Query()["force"]; present {
		var err error
		if len(values) != 1 {
			writeProductError(w, http.StatusBadRequest, ErrorNodeDeleteForceInvalid, "force must be a single boolean", nil)
			return
		}
		force, err = strconv.ParseBool(values[0])
		if err != nil {
			writeProductError(w, http.StatusBadRequest, ErrorNodeDeleteForceInvalid, "force must be a single boolean", nil)
			return
		}
	}
	withIdle, ok := singleBoolQuery(w, r, "delete_stopped_deployments")
	if !ok {
		return
	}
	deleter := deployment.NewNodeDeleter(a.d.Store, a.agentUninstall(), a.d.NodeSync)
	err := deleter.Delete(r.Context(), chi.URLParam(r, "uuid"), deployment.NodeDeletion{Force: force, WithIdle: withIdle, By: requestDeleter(r)})
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, nodeDeleteResponse{Status: "deleted", AgentUninstalled: !force})
}

// agentUninstall uninstalls an agent through the node installer, nil when it
// cannot.
func (a *apiHandlers) agentUninstall() deployment.AgentUninstall {
	uninstaller, ok := a.d.NodeInstaller.(interface {
		UninstallAgent(context.Context, provision.SSHProbeRequest) error
	})
	if !ok {
		return nil
	}
	return func(ctx context.Context, node *store.Node, credential *store.NodeSSHCredential, secrets store.NodeSSHSecrets) error {
		return uninstaller.UninstallAgent(ctx, provision.SSHProbeRequest{
			Host: credential.Host, Port: credential.Port, User: credential.User,
			// The token picks this node's agent on a host that runs several.
			ServerURL: node.ServerURL, Token: node.Token,
			SSHAuth: provision.SSHAuth{
				Password: secrets.Password, PrivateKeyPEM: secrets.PrivateKeyPEM, PlatformKey: a.platformKey(),
			},
		})
	}
}
