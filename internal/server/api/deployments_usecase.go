package api

import (
	"context"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/planning"
)

// deployments is the deployment use cases over the handlers' dependencies.
// The service keeps no state, so the handlers build it per request.
func (a *apiHandlers) deployments() *deployment.Service {
	d := a.storeDeploymentDeps()
	d.Marketplace = a.d.Outside.Marketplace
	d.Online, d.UCXNetlinkHang, d.NodeSync, d.CallNode = a.d.Online, a.ucxNetlinkHangOf(), a.d.NodeSync, a.d.CallNode
	d.ImageExists, d.CatalogPackages, d.Networks, d.AfterAutomaticPick = a.d.ImageExists, a.d.CatalogPackages, a.d.Networks, afterAutomaticPick
	d.NodeCaps, d.HostMemory, d.ResourceLimitsUnavailable = a.d.NodeCaps, a.hostMemory, a.resourceLimitsUnavailableOf()
	if a.d.Extensions.CountLimits != nil {
		d.CountLimits = a.d.Extensions.CountLimits
	}
	return deployment.New(d)
}

// storeDeployments is the deployment service for what reads only the store
// and the model sources: a model's metadata (FetchModelMeta) and the nodes
// requirements name (CandidateNodes). It is built without the agent
// sessions, so a catalog route or a list that needs only these does not
// reach them (ADR 0126 decision 3); a use case that needs more takes
// deployments.
func (a *apiHandlers) storeDeployments() *deployment.Service {
	return deployment.New(a.storeDeploymentDeps())
}

func (a *apiHandlers) storeDeploymentDeps() deployment.Deps {
	// Without the app's fetcher the server reads a source itself, through
	// the outbound policy every request it makes obeys; a model diagnostic
	// still probes only with the app's fetcher, as it always has.
	readMeta := func(ctx context.Context, source, repo, revision, subfolder string, candidates []string) (*modelmeta.Meta, error) {
		client := &http.Client{Transport: a.outboundTransport()}
		defer client.CloseIdleConnections()
		return modelmeta.FetchFrom(ctx, source, repo, revision, subfolder, candidates, client, planning.ModelLogins(a.d.Store))
	}
	return deployment.Deps{Store: a.d.Store, Log: a.d.Log, FetchModelMeta: a.d.FetchModelMeta, ReadModelMeta: readMeta}
}

// useCaseStatus is the HTTP status of a use case's refusal.
func useCaseStatus(err error) int {
	switch deployment.KindOf(err) {
	case deployment.KindInvalid:
		return http.StatusBadRequest
	case deployment.KindConflict:
		return http.StatusConflict
	case deployment.KindNotFound:
		return http.StatusNotFound
	case deployment.KindForbidden:
		return http.StatusForbidden
	case deployment.KindUpstream:
		return http.StatusBadGateway
	case deployment.KindUnprocessable:
		return http.StatusUnprocessableEntity
	default:
		return http.StatusInternalServerError
	}
}

// writeUseCaseErr answers a use case's refusal with the status its Kind
// maps to.
func writeUseCaseErr(w http.ResponseWriter, err error) {
	writeErr(w, useCaseStatus(err), err)
}

// afterAutomaticPick, when set, runs right after the server picked a node
// for a create and before the create re-checks it
// (deployment.Deps.AfterAutomaticPick).
var afterAutomaticPick func(nodeUUID string)

// createDeployment creates a deployment (deployment.Service.Create).
func (a *apiHandlers) createDeployment(w http.ResponseWriter, r *http.Request) {
	var req dto.DeployRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	checks, risks := r.Header.Values("X-Community-Check"), r.Header.Values("X-Accepted-Risks")
	if len(checks)+len(risks) > 0 {
		if len(checks) != 1 || checks[0] == "" || len(risks) != 1 {
			writeProductError(w, http.StatusBadRequest, messages.ErrorCommunityPreview, "expected one deployment check and an explicit risk acknowledgement", nil)
			return
		}
		if !validCommunityKey(r) {
			writeProductError(w, http.StatusBadRequest, messages.ErrorCommunityKey, "invalid idempotency key", nil)
			return
		}
		req.CommunityConfirmation = &dto.CommunityConfirmation{Token: checks[0], AcceptedRisks: risks[0], IdempotencyKey: r.Header.Get("Idempotency-Key")}
	}
	created, err := a.deployments().Create(r.Context(), a.deploymentCaller(r), req)
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	result := a.deploymentAnswer(r, created.Deployment)
	result.Warnings = created.Warnings
	writeJSON(w, http.StatusCreated, result)
}

// evaluate previews a create request for the deploy form
// (deployment.Service.Evaluate).
func (a *apiHandlers) evaluate(w http.ResponseWriter, r *http.Request) {
	var req dto.EvaluateRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	resp, err := a.deployments().EvaluateAs(r.Context(), a.deploymentCaller(r), req)
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}
