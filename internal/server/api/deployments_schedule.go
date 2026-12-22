package api

// A deployment's schedule and node replacement: orders given in
// advance that the scheduling automation (internal/server/automation) carries
// out as an operator's own orders.

import (
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Bounds of the schedule look-ahead.
const (
	scheduleNextHorizonDays = 8
)

// deploymentSchedule is the schedule of the deployment the path names, read
// in the request's tenant; it writes the response when there is none. The
// schedule use cases need the store alone, so they are built apart from
// a.deployments, which reaches the agent sessions (ADR 0126 decision 3).
func (a *apiHandlers) deploymentSchedule(w http.ResponseWriter, r *http.Request) (*deployment.DeploymentSchedule, bool) {
	schedule, err := deployment.NewSchedules(a.inTenant(r), a.d.Store).Of(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeUseCaseErr(w, err)
		return nil, false
	}
	return schedule, true
}

func (a *apiHandlers) listSchedule(w http.ResponseWriter, r *http.Request) {
	schedule, ok := a.deploymentSchedule(w, r)
	if !ok {
		return
	}
	rows, err := schedule.List()
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	items := make([]dto.LifecycleSchedule, 0, len(rows))
	for _, row := range rows {
		items = append(items, scheduleDTO(row, time.Now().UTC()))
	}
	writeJSON(w, http.StatusOK, dto.List[dto.LifecycleSchedule]{Items: items, Total: len(items)})
}

func (a *apiHandlers) createSchedule(w http.ResponseWriter, r *http.Request) {
	schedule, ok := a.deploymentSchedule(w, r)
	if !ok {
		return
	}
	var req dto.LifecycleScheduleRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	row, err := schedule.Create(req)
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, scheduleDTO(*row, time.Now().UTC()))
}

func (a *apiHandlers) updateSchedule(w http.ResponseWriter, r *http.Request) {
	schedule, ok := a.deploymentSchedule(w, r)
	if !ok {
		return
	}
	// The order is looked up before the body is read: one that does not
	// exist is a 404 whatever the body says.
	order, err := schedule.Order(parseUint(chi.URLParam(r, "sid")))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	var req dto.LifecycleScheduleRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	row, err := order.Replace(req)
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, scheduleDTO(*row, time.Now().UTC()))
}

func (a *apiHandlers) deleteSchedule(w http.ResponseWriter, r *http.Request) {
	schedule, ok := a.deploymentSchedule(w, r)
	if !ok {
		return
	}
	if err := schedule.Delete(parseUint(chi.URLParam(r, "sid"))); err != nil {
		writeUseCaseErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// automationSchedule is deployment.AutomationSchedule as the API shows an
// order: one the automation skips names no occurrence, so it shows none either.
func automationSchedule(row store.LifecycleSchedule) automation.Schedule {
	s, err := deployment.AutomationSchedule(row)
	if err != nil {
		return automation.Schedule{}
	}
	return s
}

func scheduleDTO(row store.LifecycleSchedule, now time.Time) dto.LifecycleSchedule {
	out := dto.LifecycleSchedule{
		ID: row.ID, Action: row.Action, Weekdays: []int{}, Time: fmt.Sprintf("%02d:%02d", row.Minute/60, row.Minute%60),
		Timezone: row.Timezone, SleepLevel: row.SleepLevel, Enabled: row.Enabled,
	}
	if row.Action == store.ScheduleActionReplicas {
		// A PD role may be scheduled down to 0, so the count is stated even then.
		out.Replicas, out.Role = &row.Replicas, row.Role
	}
	for day := 0; day < 7; day++ {
		if row.Weekdays&(1<<day) != 0 {
			out.Weekdays = append(out.Weekdays, day)
		}
	}
	if row.Enabled {
		if next := automationSchedule(row).Occurrences(now, now.AddDate(0, 0, scheduleNextHorizonDays)); len(next) > 0 {
			at := next[0].UTC()
			out.NextAt = &at
		}
	}
	return out
}

// endWakeWaiting withdraws every wake of the deployment that waits for room.
func (a *apiHandlers) endWakeWaiting(w http.ResponseWriter, r *http.Request) {
	tenant := a.inTenant(r)
	dep, err := tenant.Deployment(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	defer a.orders().Lock()()
	insts, err := tenant.InstancesForDeployment(dep.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	var waiting []string
	for _, in := range insts {
		if in.WakeWaitingSince != nil {
			waiting = append(waiting, in.UUID)
		}
	}
	if err := a.d.Store.EndWakeWaiting(dep.ID, waiting); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	slices.Sort(waiting)
	if waiting == nil {
		waiting = []string{}
	}
	writeJSON(w, http.StatusOK, dto.List[string]{Items: waiting, Total: len(waiting)})
}

// scheduleCapabilitiesDTO is what a deployment's schedule may order, as the
// deployment DTO carries it for the schedule editor.
func scheduleCapabilitiesDTO(c planning.ScheduleCapabilities) dto.ScheduleCapabilities {
	out := dto.ScheduleCapabilities{Sleep: dto.EligibilityOf(c.Sleep), Wake: dto.EligibilityOf(c.Wake), Replicas: []dto.ReplicaCapability{}}
	for _, r := range c.Replicas {
		out.Replicas = append(out.Replicas, dto.ReplicaCapability{Role: r.Role, Minimum: r.Lowest, Maximum: r.Highest, OK: r.Refusal == "", Reason: r.Refusal})
	}
	return out
}
