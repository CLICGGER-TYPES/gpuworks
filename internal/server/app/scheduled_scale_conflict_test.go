package app

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// writeBetween runs meanwhile right before each scheduled placement write:
// after the schedule read the deployment and judged its change.
type writeBetween struct {
	*store.Store
	meanwhile func(attempt int)
	attempts  int
}

func (s *writeBetween) ScheduleDeploymentPlacement(ctx context.Context, id uint, from, placement, nodeIDs string, nodeID uint, events ...store.EventRecord) error {
	s.attempts++
	s.meanwhile(s.attempts)
	return s.Store.ScheduleDeploymentPlacement(ctx, id, from, placement, nodeIDs, nodeID, events...)
}

// A schedule that scales one PD role while an operator scales the other
// keeps both changes: its write is refused, and it judges the deployment
// again as the operator left it. When it is changed again before the second
// write too, the order is recorded as failed and the operator's changes
// stay.
//
//	go test ./internal/server/app -count=1 -run '^TestScheduledRoleScaleKeepsAConcurrentOperatorChange$'
func TestScheduledRoleScaleKeepsAConcurrentOperatorChange(t *testing.T) {
	for _, tc := range []struct {
		name            string
		changes         int // how many of the schedule's writes the operator gets ahead of
		prefill, decode int
		event, reason   string
	}{
		{"changed once", 1, 0, 2, automation.EventAutoScale, ""},
		{"changed every time", 2, 1, 1, automation.EventScheduleActionFailed, messages.ErrorStateChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter, st, dep := pdAutomationFixture(t)
			resolve := network.New(st, network.StoreCatalog{Store: st}).Resolve
			operator := planning.Scaling{Store: st, Resolve: resolve}
			between := &writeBetween{Store: st, meanwhile: func(attempt int) {
				if attempt > tc.changes {
					return
				}
				// One more decode, then back to one.
				if err := operator.ScaleScheduled(dep.ID, "decode", 1+attempt%2); err != nil {
					t.Fatal(err)
				}
			}}
			adapter.scale = planning.Scaling{Store: between, Resolve: resolve, Scheduling: true}.ScaleScheduled
			past := time.Now().Add(-time.Minute).In(time.Local)
			order := store.LifecycleSchedule{DeploymentID: dep.ID, Action: store.ScheduleActionReplicas, Weekdays: automation.AllWeekdays, Minute: past.Hour()*60 + past.Minute(), Replicas: 0, Role: "prefill", Enabled: true}
			if err := st.CreateLifecycleSchedule(&order); err != nil {
				t.Fatal(err)
			}
			if err := st.DB().Model(&store.LifecycleSchedule{}).Where("id = ?", order.ID).Update("last_fired_at", time.Now().Add(-2*time.Hour).UTC()).Error; err != nil {
				t.Fatal(err)
			}
			automation.New(adapter, adapter, adapter.log).Tick()
			rows, err := st.DeploymentEventsByCode(dep.ID, []string{automation.EventAutoScale, automation.EventScheduleActionFailed}, 10)
			if err != nil || len(rows) != 1 || rows[0].Code != tc.event {
				t.Fatalf("events = %+v err=%v, want one %s", rows, err, tc.event)
			}
			var params map[string]any
			if err := json.Unmarshal([]byte(rows[0].Data), &params); err != nil {
				t.Fatal(err)
			}
			if code, _ := params["reason_code"].(string); code != tc.reason {
				t.Fatalf("reason_code = %q, want %q", code, tc.reason)
			}
			if between.attempts != 2 {
				t.Fatalf("the schedule wrote %d times, want 2", between.attempts)
			}
			if prefill, decode := pdUnitCounts(t, st, dep.ID); prefill != tc.prefill || decode != tc.decode {
				t.Fatalf("units = %d prefill %d decode, want %d and %d", prefill, decode, tc.prefill, tc.decode)
			}
		})
	}
}
