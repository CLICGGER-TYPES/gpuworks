package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// slurmCloudListWait bounds what one request waits for a cloud account's
// cluster listing. A var so a test can shorten the wait.
var slurmCloudListWait = 5 * time.Second

// slurmCloud is what the entries' views ask of the cloud accounts, nil
// without a provider service.
func (a *apiHandlers) slurmCloud() *slurmcluster.Cloud {
	if a.d.Providers == nil {
		return nil
	}
	return &slurmcluster.Cloud{
		Targets: func(providerID uint, listing func() (provider.HPCClusterList, error)) (slurmcluster.Targets, error) {
			return a.d.Providers.SlurmApplyTargets(providerID, listing)
		},
		Clusters: a.d.Providers.CachedHPCClusters,
		Wait:     slurmCloudListWait,
	}
}

// slurmManagerNodes runs commands on the clusters' manager nodes, nil without
// a provider service.
func (a *apiHandlers) slurmManagerNodes() slurmcluster.ManagerNodes {
	if a.d.Providers == nil {
		return nil
	}
	return a.d.Providers
}

// slurmApplyOutcome is what the manager node did, as the API shows it.
func slurmApplyOutcome(res provider.SlurmApplyResult, cluster dto.SlurmCluster) dto.SlurmApplyOutcome {
	out := dto.SlurmApplyOutcome{
		Status: "ok", ManagerInstance: res.ManagerInstance, Steps: make([]dto.SlurmApplyStep, 0, len(res.Steps)),
		Gres:       dto.SlurmApplyGres{Added: nonNil(res.Added), Present: nonNil(res.Present), NoGPUGres: nonNil(res.NoGPUGres)},
		Distribute: dto.SlurmApplyDistribute{Shared: res.Shared, OK: res.DistributeOK, Failed: nonNil(res.DistributeFailed)},
		Resumed:    nonNil(res.Resumed), ResumeFailed: nonNil(res.ResumeFailed), Reach: slurmReachDTO(res.Reach), Cluster: cluster,
	}
	for _, s := range res.Steps {
		out.Steps = append(out.Steps, dto.SlurmApplyStep{ID: s.ID, Status: s.Status})
	}
	if res.Partial() {
		out.Status = "partial"
	}
	return out
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// applySlurmCluster answers POST /slurm/clusters/{uuid}/apply
// (slurmcluster.Memory.Apply). The body says dry_run: true runs the check
// alone and answers what the setup would do (slurmApplyCheck), false carries
// it out.
func (a *apiHandlers) applySlurmCluster(w http.ResponseWriter, r *http.Request) {
	var req dto.SlurmApplyRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.DryRun == nil {
		slurmInvalid(w, "dry_run", "say true to check or false to apply")
		return
	}
	run, err := a.slurm.Apply(r.Context(), a.d.Store.SlurmClusterRepo(), a.slurmManagerNodes(), chi.URLParam(r, "uuid"), *req.DryRun)
	if err != nil {
		writeSlurmApplyError(w, err)
		return
	}
	view, err := a.slurmClusterView(r.Context(), run.Entry, a.enrollmentOffered(r))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	res := run.Result
	if *req.DryRun {
		writeJSON(w, http.StatusOK, slurmApplyCheck(res, view))
		return
	}
	out := slurmApplyOutcome(res, view)
	if a.d.Log != nil {
		a.d.Log.Info("slurm cluster applied", "cluster", run.Entry.Name, "manager", res.ManagerInstance, "status", out.Status,
			"gres_added", len(res.Added), "resumed", len(res.Resumed))
	}
	writeJSON(w, http.StatusOK, out)
}

// removeSlurmCluster answers POST /slurm/clusters/{uuid}/remove: one of the
// two steps of taking the setup out of the cluster again
// (slurmcluster.Memory.Remove).
func (a *apiHandlers) removeSlurmCluster(w http.ResponseWriter, r *http.Request) {
	var req dto.SlurmRemoveRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	run, err := a.slurm.Remove(r.Context(), a.d.Store.SlurmClusterRepo(), a.slurmManagerNodes(), chi.URLParam(r, "uuid"), req.Step)
	if err != nil {
		writeSlurmApplyError(w, err)
		return
	}
	view, err := a.slurmClusterView(r.Context(), run.Entry, a.enrollmentOffered(r))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	res, status := run.Result, "ok"
	if res.RemoveNoop {
		status = "noop"
	}
	if a.d.Log != nil {
		a.d.Log.Info("slurm cluster removal step", "cluster", run.Entry.Name, "step", req.Step, "manager", res.ManagerInstance, "status", status)
	}
	writeJSON(w, http.StatusOK, dto.SlurmRemoveOutcome{Step: req.Step, Status: status, ManagerInstance: res.ManagerInstance,
		WaitSeconds: res.IntervalSeconds, NextStep: run.NextStep, Cluster: view})
}

// writeSlurmApplyError answers why an apply or a removal step did not run or
// finish: the setup's errors under their codes, with the status their Kind
// maps to (writeSlurmErr). A refusal of the request is 409; a step the cloud
// or the manager node did not complete is 424, as every other provider
// failure is.
func writeSlurmApplyError(w http.ResponseWriter, err error) {
	var (
		notApplicable *provider.SlurmApplyNotApplicableError
		permission    *provider.SlurmApplyPermissionError
		failed        *provider.SlurmApplyFailedError
	)
	switch {
	case errors.As(err, &notApplicable):
		err = wrapProductError(messages.ErrorSlurmApplyNotApplicable, err.Error(), map[string]any{"reason": notApplicable.Reason}, err)
	case errors.Is(err, provider.ErrSlurmApplyManagerUnknown):
		err = wrapProductError(messages.ErrorSlurmApplyManagerUnknown, err.Error(), nil, err)
	case errors.As(err, &permission):
		err = wrapProductError(messages.ErrorSlurmApplyPermissionMissing, err.Error(), map[string]any{"permission": permission.Permission}, err)
	case errors.As(err, &failed):
		params := map[string]any{"step": failed.Step, "reason": failed.Reason, "output": failed.Output}
		if failed.URL != "" {
			params["url"] = failed.URL
		}
		if failed.Kind != "" {
			params["kind"] = failed.Kind
		}
		err = wrapProductError(messages.ErrorSlurmApplyFailed, err.Error(), params, err)
	case errors.Is(err, store.ErrNotFound):
		// The cloud account the entry came from is gone.
		writeErr(w, http.StatusConflict, wrapProductError(messages.ErrorSlurmApplyNotApplicable, err.Error(), map[string]any{"reason": messages.SlurmApplyReasonNoProvider}, err))
		return
	}
	writeSlurmErr(w, err)
}
