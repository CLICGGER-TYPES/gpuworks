package api

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Node scheduling wire names. Schedulable is the stored zero value.
const nodeSchedulableName = "schedulable"

func nodeSchedulingName(s store.NodeScheduling) string {
	if s == store.NodeSchedulable {
		return nodeSchedulableName
	}
	return string(s)
}

func parseNodeScheduling(name string) (store.NodeScheduling, bool) {
	if name == nodeSchedulableName {
		return store.NodeSchedulable, true
	}
	s := store.NodeScheduling(name)
	return s, s != store.NodeSchedulable && s.Valid()
}

// setNodeScheduling cordons a node, drains it, or makes it schedulable
// again. Cordoned, it takes no new replica and what runs there keeps
// running; draining, the controller also replaces each replica a pool placed
// there on another node, one at a time per deployment, before retiring it
// (controller.nodeDrain). Schedulable again, every waiting deployment is
// retried at once. A node a scheduling holder holds cannot be made
// schedulable (409 with the holder's code); it can be cordoned or drained.
func (a *apiHandlers) setNodeScheduling(w http.ResponseWriter, r *http.Request) {
	var req dto.NodeSchedulingRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	scheduling, ok := parseNodeScheduling(req.Scheduling)
	if !ok {
		writeProductError(w, http.StatusBadRequest, ErrorFieldInvalid, "scheduling must be schedulable, cordoned or draining", map[string]any{"field": "scheduling", "detail": req.Scheduling})
		return
	}
	node, err := a.d.Store.SetNodeScheduling(chi.URLParam(r, "uuid"), scheduling)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if errors.Is(err, store.ErrNodeHeld) {
		// An extension holds the node: the error carries its code and
		// params, which the operator is shown.
		writeErr(w, http.StatusConflict, err)
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, a.nodeView(node))
}

// setCardScheduling stops one card's scheduling, or makes it schedulable
// again. Both decisions persist until the operator changes them; reports
// keep health facts current without revoking scheduling. The node comes back,
// cards included, as GET /nodes/{uuid} returns it.
func (a *apiHandlers) setCardScheduling(w http.ResponseWriter, r *http.Request) {
	var req dto.CardSchedulingRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	to := store.CardScheduling(req.Scheduling)
	if !to.Valid() {
		writeProductError(w, http.StatusBadRequest, ErrorFieldInvalid, "scheduling must be stopped or schedulable", map[string]any{"field": "scheduling", "detail": req.Scheduling})
		return
	}
	ident := accelerator.CardIdent(req.UUID, req.PCIeBDF)
	if ident == "" {
		writeProductError(w, http.StatusBadRequest, ErrorFieldInvalid, "pcie_bdf or uuid names the card", map[string]any{"field": "pcie_bdf"})
		return
	}
	uuid := chi.URLParam(r, "uuid")
	_, err := a.d.Store.SetCardScheduling(uuid, ident, to)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, err)
		return
	case errors.Is(err, store.ErrCardNotOwned):
		writeProductError(w, http.StatusConflict, ErrorCardNotOwned, "the card is not this node's to use", map[string]any{"pcie_bdf": req.PCIeBDF})
		return
	case errors.Is(err, store.ErrCardRuntimeRefused):
		// The node's runtime does not carry this card's vendor: the error
		// carries the runtime refusal's product code and params.
		writeErr(w, http.StatusConflict, err)
		return
	case errors.Is(err, store.ErrCardHeld):
		// An extension holds the card: the error carries its code and
		// params, which the operator is shown.
		writeErr(w, http.StatusConflict, err)
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	node, err := a.d.Store.NodeWithGPUs(uuid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, a.nodeView(node))
}

// nodeReplicas answers GET /nodes/{uuid}/replicas (deployment.NodeReplicas).
func (a *apiHandlers) nodeReplicas(w http.ResponseWriter, r *http.Request) {
	on, err := a.nodeReplicaList().Of(chi.URLParam(r, "uuid"))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dto.NodeReplicas{DrainOffline: on.DrainOffline, Scheduling: nodeSchedulingName(on.Scheduling), Items: on.Replicas})
}

func (a *apiHandlers) nodeReplicaList() *deployment.NodeReplicas {
	return deployment.NewNodeReplicas(a.d.Store, a.d.Online, instanceRuntimeFailure)
}

// evictNode answers POST /nodes/{uuid}/evict with the leaders it set draining
// (deployment.NodeEvictor).
func (a *apiHandlers) evictNode(w http.ResponseWriter, r *http.Request) {
	evicted, err := deployment.NewNodeEvictor(a.d.Store, a.deploymentUnitMatch).Evict(chi.URLParam(r, "uuid"), a.operatorName(r))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, dto.NodeEviction{Evicted: evicted})
}
