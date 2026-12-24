package api

import (
	"cmp"
	"net/http"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// listDeployments answers GET /deployments. With page or page_size it returns
// one dto.DeploymentPage of list rows, filtered by q (a substring of the
// name, the served name or the model's name) and state (effective states,
// comma separated) and node (runtime node UUIDs, comma separated).
// Without paging, matches are returned as full dto.Deployment objects.
//
// Either way the rows are read with a fixed number of queries; only the
// requested page is turned into DTOs. A page is ordered by sort (one of
// deploymentListSorts, "-" for descending), after filtering and before paging.
func (a *apiHandlers) listDeployments(w http.ResponseWriter, r *http.Request) {
	query, err := parseListQuery(r, deploymentListStates)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	order, err := deploymentListSorts.parse(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	nodes, err := listValues(r, "node", nil)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	rows, deps, _, err := a.listRows(r)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// Every deployment's state, worked out once for the snapshot: the state
	// filter and the state order read it.
	states := rows.States()
	matched := make([]*store.Deployment, 0, len(deps))
	nodeOptions := map[string]dto.DeploymentNodeOption{}
	for i := range deps {
		runtimeNodes, _ := deploymentRuntimeNodes(rows, rows.Instances(deps[i].ID))
		nodeMatches := len(nodes) == 0
		for _, node := range runtimeNodes {
			nodeOptions[node.NodeUUID] = dto.DeploymentNodeOption{UUID: node.NodeUUID, Name: node.NodeName}
			nodeMatches = nodeMatches || nodes[node.NodeUUID]
		}
		if nodeMatches && deploymentMatches(rows, states, &deps[i], query) {
			matched = append(matched, &deps[i])
		}
	}
	deploymentListSorters(rows, states).apply(matched, order)
	// The rows shown read their progress again; which rows match, and their
	// order, come from the list as a whole.
	shown := matched
	if query.paged {
		start, end := query.window(len(matched))
		shown = matched[start:end]
	}
	pageRows, err := rows.Fresh(deploymentIDsOf(shown))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// Without page parameters every match comes back in full; the filters
	// and order apply either way.
	if !query.paged {
		out := make([]dto.Deployment, 0, len(matched))
		for _, d := range matched {
			out = append(out, a.deploymentDTOFrom(pageRows, d, false))
		}
		if !a.readsLaunchSecrets(r) {
			for i := range out {
				maskDeployment(&out[i], matched[i])
			}
		}
		writeJSON(w, http.StatusOK, dto.NewList(out))
		return
	}
	page := pageOf(matched, query, func(page []*store.Deployment) []dto.DeploymentListItem {
		items := make([]dto.DeploymentListItem, 0, len(page))
		for _, d := range page {
			full := a.deploymentDTOFrom(pageRows, d, false)
			items = append(items, deploymentListItem(full, deploymentPreparationSummary(d, full.ModelProgress)))
		}
		return items
	})
	options := make([]dto.DeploymentNodeOption, 0, len(nodeOptions))
	for _, option := range nodeOptions {
		options = append(options, option)
	}
	slices.SortFunc(options, func(a, b dto.DeploymentNodeOption) int {
		return cmp.Or(compareText(a.Name, b.Name), cmp.Compare(a.UUID, b.UUID))
	})
	writeJSON(w, http.StatusOK, dto.DeploymentPage{ListPage: page, NodeOptions: options})
}

// deploymentListSorts names the orders GET /deployments offers; the
// comparisons read the lookup, so the ones that sort are built per request.
var deploymentListSorts = deploymentListSorters(nil, nil)

// deploymentListSorters are the orders GET /deployments offers, by the
// deployment list's column keys; states are the rows' (ListRows.States).
func deploymentListSorters(rows deployment.Rows, states map[uint]string) listSorters[*store.Deployment] {
	modelName := func(d *store.Deployment) string {
		if model := rows.Model(d.ModelID); model != nil {
			return model.Name
		}
		return ""
	}
	return listSorters[*store.Deployment]{
		"name":  func(a, b *store.Deployment) int { return compareText(a.Name, b.Name) },
		"model": func(a, b *store.Deployment) int { return compareText(modelName(a), modelName(b)) },
		"state": func(a, b *store.Deployment) int { return cmp.Compare(states[a.ID], states[b.ID]) },
		"replicas": func(a, b *store.Deployment) int {
			return cmp.Compare(deploymentListReplicas(a), deploymentListReplicas(b))
		},
		"created_at": func(a, b *store.Deployment) int { return a.CreatedAt.Compare(b.CreatedAt) },
	}
}

// deploymentListReplicas counts requested service replicas, including both PD
// roles. The stored Replicas field only configures ordinary deployments.
func deploymentListReplicas(d *store.Deployment) int {
	if pd, err := planning.PDOf(d.Placement); err == nil && pd != nil {
		return pd.InstanceCount()
	}
	return d.Replicas
}

// deploymentMatches applies a list query's filters to one deployment.
func deploymentMatches(rows deployment.Rows, states map[uint]string, d *store.Deployment, query listQuery) bool {
	modelName := ""
	if model := rows.Model(d.ModelID); model != nil {
		modelName = model.Name
	}
	if !query.matchesSearch(d.Name, d.ServedName, modelName) {
		return false
	}
	if len(query.states) == 0 {
		return true
	}
	return query.matchesState(states[d.ID])
}

// deploymentListItem is the list row of a deployment DTO; preparation is the
// one line it shows of the DTO's model progress.
func deploymentListItem(d dto.Deployment, preparation *dto.ModelNodePresence) dto.DeploymentListItem {
	// PD readiness already accounts for sleeping instances and incomplete
	// multi-node groups. Reuse the role summary rather than count containers.
	if d.PD != nil {
		desired, ready := 0, 0
		for _, role := range d.PD.Roles {
			desired += role.Desired
			ready += role.Ready
		}
		d.Replicas, d.ReadyReplicas = desired, &ready
	}
	return dto.DeploymentListItem{
		Preparation: preparation, ID: d.ID, Name: d.Name, TemplateID: d.TemplateID, TemplateDeviated: d.TemplateDeviated,
		Engine: d.Engine, Image: d.Image, ModelID: d.ModelID, ModelName: d.ModelName, ServedName: d.ServedName,
		NodeUUID: d.NodeUUID, NodeName: d.NodeName, NodeNames: d.NodeNames, ImageSourcesOutdated: d.ImageSourcesOutdated,
		// The row shows where the replicas run as well as where they were
		// asked to run; both come from the DTO so the row and the drawer can
		// never disagree about either.
		RuntimeNodes: d.RuntimeNodes, RuntimeNodeNames: d.RuntimeNodeNames,
		DesiredState: d.DesiredState, RuntimeState: d.RuntimeState, State: d.State,
		AsleepReplicas: d.AsleepReplicas, SleepLevel: d.SleepLevel, Sleepable: d.Sleepable, Replicas: d.Replicas,
		ReadyReplicas: d.ReadyReplicas, Health: d.Health,
		Operations: d.Operations, CreatedAt: d.CreatedAt, CloneEligible: d.CloneEligible,
	}
}
