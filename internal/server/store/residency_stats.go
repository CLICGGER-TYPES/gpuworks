package store

import (
	"encoding/json"

	"gpuworks.ai/gpuworks/internal/server/schedactivity/activitymodel"
)

// Trigger the residency arbiter gives its preempting orders, as the
// automation writes it: pinned by app/scheduling_catalogue_test.go.
const triggerPreempt = "preempt"

// IsYield reports whether an event records a yield: a deployment put to sleep
// so that another could have its cards. It is either the residency arbiter's
// preemption (an automatic sleep whose trigger is preempt) or an operator's
// yielding wake (YIELDED_FOR_WAKE, on the deployment that gave way). This is
// the one definition every count of yields (the overview, the timeline, the
// sharing stats) goes by.
func IsYield(ev InstanceEvent) bool {
	switch ev.Code {
	case EventYieldedForWake:
		return true
	case EventAutoSleep:
		var data struct {
			Trigger string `json:"trigger"`
		}
		return json.Unmarshal([]byte(ev.Data), &data) == nil && data.Trigger == triggerPreempt
	}
	return false
}

// IsAutoWake reports whether an event records a wake the platform ordered (a
// request, a resume, a schedule).
func IsAutoWake(ev InstanceEvent) bool { return ev.Code == EventAutoWake }

// EventForDeployment is the deployment an event's params say it acted for
// (for_deployment: the one a yield made room for), 0 when they name none. It
// is the one reader of that key.
func EventForDeployment(data string) uint {
	if data == "" {
		return 0
	}
	var params struct {
		ForDeployment uint `json:"for_deployment"`
	}
	if json.Unmarshal([]byte(data), &params) != nil {
		return 0
	}
	return params.ForDeployment
}

// ResidencySwitches counts, over a window, how often a deployment changed
// places with others on its cards.
type ResidencySwitches = activitymodel.ResidencySwitches

// ResidencyDeployment is what the timeline names a deployment by.
type ResidencyDeployment = activitymodel.ResidencyDeployment

// SharingFigures is what a row of the sharing stats counts for a deployment.
type SharingFigures = activitymodel.SharingFigures

// ResidencyDeployments names the deployments by id, including ones deleted
// since (their name is kept for the usage reports); a deployment that is
// neither has no entry.
func (s *Store) ResidencyDeployments(ids []uint) (map[uint]ResidencyDeployment, error) {
	out := map[uint]ResidencyDeployment{}
	if len(ids) == 0 {
		return out, nil
	}
	var live []Deployment
	if err := acrossTenants(s.reader()).db.Select(append([]string{"id", "name", "created_at"}, yieldPolicyColumns...)).Where("id IN ?", ids).Find(&live).Error; err != nil {
		return nil, err
	}
	for _, d := range live {
		out[d.ID] = ResidencyDeployment{ID: d.ID, Name: d.Name, Yield: d.Policy().Yield, Since: d.CreatedAt.UTC()}
	}
	var gone []DeletedDeployment
	if err := acrossTenants(s.reader()).db.Where("id IN ?", ids).Find(&gone).Error; err != nil {
		return nil, err
	}
	for _, d := range gone {
		if _, ok := out[d.ID]; !ok {
			out[d.ID] = ResidencyDeployment{ID: d.ID, Name: d.Name, Deleted: true, Until: d.DeletedAt.UTC()}
		}
	}
	return out, nil
}
