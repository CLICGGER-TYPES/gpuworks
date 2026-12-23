package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Slurm clusters join like Kubernetes ones: an administrator creates the
// entry here, runs the setup command it renders on the cluster's controller,
// and the health check that command installs puts an agent on every GPU node
// (see the slurmboot package for the scripts). Each agent trades the entry's
// enrollment token for a node token of its own (POST /slurm/enroll).

func slurmInvalid(w http.ResponseWriter, field, reason string) {
	writeProductError(w, http.StatusBadRequest, ErrorSlurmClusterInvalid, field+": "+reason, map[string]any{"field": field, "reason": reason})
}

// slurmClusterCategory is the platform type a cluster connected on its own is
// listed under, and what it connects, as provider.Categories declares them.
func slurmClusterCategory() (string, []dto.PlatformResource) {
	for _, c := range provider.Categories() {
		if c.ClusterKind == provider.ClusterKindSlurm {
			return string(c.ID), platformResources(c.Resources)
		}
	}
	return "", []dto.PlatformResource{}
}

// slurmView is what an entry's DTO needs besides the entry: what the server
// derives of it and of the cloud account it was made from
// (slurmcluster.EntryView), and the shared storage hint.
type slurmView struct {
	slurmcluster.EntryView
	sharedStorage *dto.SlurmSharedStorageHint
}

// slurmViews derives the views of rows (slurmcluster.Memory.EntryViews) and
// adds the shared storage hint.
func (a *apiHandlers) slurmViews(ctx context.Context, rows []slurmcluster.Cluster) (map[uint]slurmView, error) {
	views, err := a.slurm.EntryViews(ctx, a.d.Store.SlurmClusterRepo(), a.slurmCloud(), rows)
	if err != nil {
		return nil, err
	}
	out := make(map[uint]slurmView, len(rows))
	for _, c := range rows {
		v := slurmView{EntryView: views[c.ID]}
		sharedDir := ""
		if a.d.Providers != nil && c.ProviderID != nil {
			sharedDir = a.d.Providers.HPCSharedModelDir(v.Account.Kind)
		}
		if hint, ok := planning.SlurmSharedStorageFor(store.SlurmClusterOf(c), sharedDir, v.Nodes, v.HasSharedStorage); ok {
			v.sharedStorage = &dto.SlurmSharedStorageHint{Name: hint.Name, Type: proto.StorageSharedDir, Path: hint.Path, LabelKey: hint.LabelKey, LabelValue: hint.LabelValue}
		}
		out[c.ID] = v
	}
	return out, nil
}

func slurmClusterDTO(c slurmcluster.Cluster, v slurmView, admin bool) dto.SlurmCluster {
	out := dto.SlurmCluster{
		ID: c.ID, UUID: c.UUID, Name: c.Name, ServerURL: c.ServerURL, SlurmClusterName: c.SlurmClusterName,
		RunAs: c.RunAs, AccountUser: c.AccountUser, InstallDir: c.InstallDir, ScriptDir: c.ScriptDir,
		SbatchArgs: c.SbatchArgs, IdleReturnSeconds: c.IdleReturnSeconds, PendingTimeoutSeconds: c.PendingTimeoutSeconds,
		Revoked: c.RevokedAt != nil, NodeCount: v.Nodes, OnlineCount: v.Online, ListAsOf: v.ListAsOf, SlurmGPUNodes: v.GPUNodes, MissingCount: v.Missing,
		MissingNodes: make([]dto.SlurmMissingNode, 0, len(v.MissingNodes)), CreatedAt: c.CreatedAt.UTC(),
		Stalled: v.Stalled, State: v.State,
	}
	for _, m := range v.MissingNodes {
		out.MissingNodes = append(out.MissingNodes, dto.SlurmMissingNode{Name: m.Name, Reason: m.Reason, NodeUUID: m.NodeUUID, SlurmState: m.SlurmState, SlurmReason: m.SlurmReason})
	}
	out.Category, out.Resources = slurmClusterCategory()
	if c.ProviderID != nil {
		out.Source = &dto.SlurmClusterSource{ProviderID: *c.ProviderID, ProviderName: v.Account.Name, ProviderKind: v.Account.Kind, ProviderClusterID: c.ProviderClusterID}
	}
	out.CanApply, out.CanRemove, out.OperationBlocked = v.CanApply, v.CanRemove, v.Blocked
	out.Waiting = slurmWaiting(v.Waiting)
	out.SharedStorageHint = v.sharedStorage
	out.DeleteWithNodesAllowed, out.DeleteWithNodesBlocker = v.DeleteAllowed, v.DeleteBlocker
	if admin {
		commands := slurmcluster.CommandsOf(c)
		out.SetupCommand, out.CheckCommand = commands.Setup, commands.Check
		out.RemoveCommand, out.UninstallAgentsCommand = commands.Remove, commands.UninstallAgents
	}
	return out
}

// slurmClusterView is one entry's DTO.
func (a *apiHandlers) slurmClusterView(ctx context.Context, c slurmcluster.Cluster, admin bool) (dto.SlurmCluster, error) {
	views, err := a.slurmViews(ctx, []slurmcluster.Cluster{c})
	if err != nil {
		return dto.SlurmCluster{}, err
	}
	return slurmClusterDTO(c, views[c.ID], admin), nil
}

// listSlurmClusters answers GET /slurm/clusters: every entry, or those in the
// enrollment states state names (comma separated), as
// slurmcluster.Memory.States says each stands; only the kept entries' views
// are derived.
func (a *apiHandlers) listSlurmClusters(w http.ResponseWriter, r *http.Request) {
	filter, err := enrollmentFilterOf(r.URL.Query())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	rows, err := a.d.Store.SlurmClusters()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	entries, err := a.slurm.InStates(a.d.Store.SlurmClusterRepo(), store.SlurmClusterModels(rows), filter)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// The commands carry the enrollment token: they go only to whoever is
	// offered it (enrollmentOffered), never to the assistant.
	admin := a.enrollmentOffered(r)
	views, err := a.slurmViews(r.Context(), entries)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	items := make([]dto.SlurmCluster, 0, len(entries))
	for _, c := range entries {
		items = append(items, slurmClusterDTO(c, views[c.ID], admin))
	}
	writeJSON(w, http.StatusOK, dto.NewList(items))
}

func (a *apiHandlers) createSlurmCluster(w http.ResponseWriter, r *http.Request) {
	var req dto.SlurmClusterRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	created, err := slurmcluster.Create(a.d.Store.SlurmClusterRepo(), slurmcluster.NewEntry{
		Name: req.Name, ServerURL: req.ServerURL, RunAs: req.RunAs, AccountUser: req.AccountUser,
		InstallDir: req.InstallDir, ScriptDir: req.ScriptDir, SbatchArgs: req.SbatchArgs,
		IdleReturnSeconds: req.IdleReturnSeconds, PendingTimeoutSeconds: req.PendingTimeoutSeconds,
		ProviderID: req.ProviderID, ProviderClusterID: req.ProviderClusterID,
	})
	if err != nil {
		writeSlurmErr(w, err)
		return
	}
	if a.d.Log != nil {
		a.d.Log.Info("slurm cluster created", "cluster", created.Name, "uuid", created.UUID)
	}
	view, err := a.slurmClusterView(r.Context(), created, a.enrollmentOffered(r))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, view)
}

func (a *apiHandlers) revokeSlurmCluster(w http.ResponseWriter, r *http.Request) {
	uuid := chi.URLParam(r, "uuid")
	if err := a.d.Store.RevokeSlurmCluster(uuid); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	c, err := a.d.Store.SlurmClusterByUUID(uuid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	view, err := a.slurmClusterView(r.Context(), store.SlurmClusterModel(*c), a.enrollmentOffered(r))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func slurmAgentSettings(c store.SlurmCluster) dto.SlurmAgentSettings {
	return dto.SlurmAgentSettings{SbatchArgs: c.SbatchArgs, IdleReturnSeconds: c.IdleReturnSeconds,
		PendingTimeoutSeconds: c.PendingTimeoutSeconds, AccountUser: c.AccountUser}
}

// slurmEnroll trades an enrollment token for the calling node's node token.
func (a *apiHandlers) slurmEnroll(w http.ResponseWriter, r *http.Request) {
	var req dto.SlurmEnrollRequest
	if !decodeJSONBodyAs(w, r, &req, jsonBody{Limit: 4096, FromAgent: true}) {
		return
	}
	node, cluster, err := a.d.Store.EnrollSlurmNode(req.Token, req.SlurmClusterName, req.NodeName)
	switch {
	case errors.Is(err, store.ErrSlurmTokenUnknown):
		writeProductError(w, http.StatusForbidden, ErrorSlurmEnrollRefused, err.Error(), map[string]any{"reason": proto.SlurmEnrollUnknownToken})
		return
	case errors.Is(err, store.ErrSlurmClusterMismatch):
		writeProductError(w, http.StatusForbidden, ErrorSlurmEnrollRefused, err.Error(), map[string]any{"reason": proto.SlurmEnrollOtherCluster})
		return
	case errors.Is(err, store.ErrSlurmNodeTaken):
		// Two agents on one node would share its cards; the agent stops rather
		// than take another entry's identity.
		var taken *store.SlurmNodeTakenError
		errors.As(err, &taken)
		writeProductError(w, http.StatusForbidden, ErrorSlurmEnrollRefused, err.Error(), map[string]any{"reason": proto.SlurmEnrollNodeTaken, "entry": taken.Entry})
		return
	case errors.Is(err, store.ErrNodeEnrollmentRefused):
		// The agent does not fall back to a saved identity on this reason
		// and asks again, at most once a minute: the node joins once the
		// fleet has room.
		writeProductError(w, http.StatusForbidden, ErrorSlurmEnrollRefused, err.Error(), enrollRefusalParams(err))
		return
	case err != nil:
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if a.d.Log != nil {
		a.d.Log.Info("slurm node enrolled", "cluster", cluster.Name, "node", node.SlurmNode, "uuid", node.UUID)
	}
	a.slurm.NodeAsked(cluster.ID)
	writeJSON(w, http.StatusOK, dto.SlurmEnrollResponse{NodeUUID: node.UUID, NodeToken: node.Token, Settings: slurmAgentSettings(*cluster)})
}
