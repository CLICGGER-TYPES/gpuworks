package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	candidatesDefaultLimit = 50
	candidatesMaxLimit     = 200
)

var modelLocalityNames = map[planning.ModelLocality]string{
	planning.ModelPresent: "present", planning.ModelFetching: "fetching", planning.ModelAbsent: "absent",
}

// deploymentCandidates answers GET /deployments/{id}/candidates with a page
// of the cluster as the deployment's next replica sees it
// (deployment.Candidates): a thousand nodes are never one response. The
// controller's latest answer is in the deployment's status.
func (a *apiHandlers) deploymentCandidates(w http.ResponseWriter, r *http.Request) {
	candidates, err := deployment.NewCandidates(deployment.CandidateDeps{
		Read: a.inTenant(r), Store: a.d.Store, Online: a.d.Online, Resolve: a.networks().Resolve,
	}).Of(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	query, err := candidatesPage(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	page, err := candidates.Page(query)
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, candidatesDTO(query, page))
}

func candidatesDTO(query deployment.CandidateQuery, page *deployment.CandidatePage) dto.DeploymentCandidates {
	out := dto.DeploymentCandidates{
		Nodes: page.Nodes, Counts: make(map[string]int, len(page.Counts)), UnmetByKey: page.UnmetByKey, Strategy: string(page.Strategy),
		Total: page.Total, Offset: query.Offset, Limit: query.Limit, Items: make([]dto.DeploymentCandidate, 0, len(page.Entries)),
	}
	for status, count := range page.Counts {
		out.Counts[string(status)] = count
	}
	for _, entry := range page.Entries {
		var reason *dto.ScheduleReason
		if entry.Reason != nil {
			reason = &dto.ScheduleReason{Code: entry.Reason.Code, Params: entry.Reason.Params}
		}
		out.Items = append(out.Items, dto.DeploymentCandidate{
			UUID: entry.Node.UUID, Name: nodeDisplayName(entry.Node), Status: string(entry.Status), Rank: entry.Rank,
			Detail: entry.Detail, Replicas: entry.Replicas, FreeGPUs: entry.FreeGPUs, GPUs: len(entry.Node.OwnedGPUs()),
			Model: modelLocalityNames[entry.Model], Reason: reason,
		})
	}
	return out
}

// candidatesPage reads which page of the candidates the request asks for.
func candidatesPage(r *http.Request) (deployment.CandidateQuery, error) {
	values := r.URL.Query()
	query := deployment.CandidateQuery{Limit: candidatesDefaultLimit, Status: planning.PoolStatus(values.Get("status"))}
	var err error
	if raw := values.Get("limit"); raw != "" {
		if query.Limit, err = strconv.Atoi(raw); err != nil || query.Limit < 1 || query.Limit > candidatesMaxLimit {
			return deployment.CandidateQuery{}, productError(ErrorFieldInvalid, "limit must be between 1 and 200", map[string]any{"field": "limit", "detail": "1..200"})
		}
	}
	if raw := values.Get("offset"); raw != "" {
		if query.Offset, err = strconv.Atoi(raw); err != nil || query.Offset < 0 {
			return deployment.CandidateQuery{}, productError(ErrorFieldInvalid, "offset must not be negative", map[string]any{"field": "offset", "detail": ">=0"})
		}
	}
	if query.Status == "" || slices.Contains(planning.PoolStatuses(), query.Status) {
		return query, nil
	}
	return deployment.CandidateQuery{}, productError(ErrorFieldInvalid, "status must be room, busy, unmet, cordoned or offline", map[string]any{"field": "status", "detail": string(query.Status)})
}

// placementStatus counts the pool replicas no instance fills and attaches
// the controller's latest scheduling reason. Only then is the latest event
// read, so a list of healthy deployments costs no query for it.
func placementStatus(rows deployment.Rows, d *store.Deployment, view replicaView) *dto.DeploymentPlacementStatus {
	if d.State != store.DeployActive {
		return nil
	}
	unscheduled := 0
	for _, slot := range view.Match.Slots {
		if slot.Unit.Pool() && slot.Inst == nil {
			unscheduled++
		}
	}
	if unscheduled == 0 {
		return nil
	}
	out := &dto.DeploymentPlacementStatus{Unscheduled: unscheduled}
	ev, found := rows.LatestScheduleEvent(d.ID)
	if !found {
		return out
	}
	var data struct {
		Scheduler *dto.ScheduleReason `json:"scheduler"`
	}
	if json.Unmarshal([]byte(ev.Data), &data) == nil && data.Scheduler != nil {
		at := ev.CreatedAt
		currentNodeNames(rows, data.Scheduler)
		out.Reason, out.At = data.Scheduler, &at
	}
	return out
}

// currentNodeNames shows the nodes a recorded pool reason names under their
// current names: the record keeps each node's UUID beside the name it had
// then, and a node renamed since would otherwise show its old name.
func currentNodeNames(rows deployment.Rows, reason *dto.ScheduleReason) {
	closest, ok := reason.Params["closest"].([]any)
	if !ok {
		return
	}
	for i, raw := range closest {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		uuid, _ := item["node"].(string)
		node := rows.NodeByUUID(uuid)
		if node == nil {
			continue
		}
		item["name"] = node.DisplayName()
		if i == 0 {
			reason.Params["node"] = item["name"]
		}
	}
}

// nodePointers addresses each of nodes in place.
func nodePointers(nodes []store.Node) []*store.Node {
	out := make([]*store.Node, len(nodes))
	for i := range nodes {
		out[i] = &nodes[i]
	}
	return out
}
