package automation

import (
	"errors"
	"slices"
	"testing"
	"time"
)

// fakeLimits is the server's limit as the automation reads it, and the
// replica counts its orders would raise.
type fakeLimits struct {
	limit   Limit
	grows   map[uint]bool
	readErr error
	judged  []bool // whether the next judged orders grow, before grows
}

func (l *fakeLimits) PlatformLimit() Limit { return l.limit }
func (l *fakeLimits) ScheduledReplicasGrow(id uint, _ string, _ int) (bool, error) {
	if len(l.judged) > 0 {
		grows := l.judged[0]
		l.judged = l.judged[1:]
		return grows, l.readErr
	}
	return l.grows[id], l.readErr
}

// A schedule's order the server's limit refuses is skipped and recorded
// with the limit's code, its occurrence handled (ADR 0131 decision 4): a
// replica order that raises the count under any limit, a wake while
// locked. Lowering the count, sleeping, and waking while growth is refused
// or the server is read-only are carried out.
//
//	go test ./internal/server/automation -run '^TestScheduledOrdersUnderALimit$' -count=1 -v
func TestScheduledOrdersUnderALimit(t *testing.T) {
	start := time.Date(2026, 12, 7, 21, 1, 0, 0, shanghai)
	growth := Limit{Limited: true, Code: "ACME_OVER_QUOTA"}
	readOnly := Limit{Limited: true, Code: "PLATFORM_READ_ONLY"}
	locked := Limit{Limited: true, Locked: true, Code: "PLATFORM_LOCKED"}
	for _, tc := range []struct {
		name   string
		limit  Limit
		action string
		grows  bool
		order  string // what is carried out, empty for none
		event  string
	}{
		{"a scale-up while growth is refused", growth, "replicas", true, "", EventScheduleActionSkipped},
		{"a scale-up while read-only", readOnly, "replicas", true, "", EventScheduleActionSkipped},
		{"a scale-up while locked", locked, "replicas", true, "", EventScheduleActionSkipped},
		{"a scale-down while growth is refused", growth, "replicas", false, "replicas 7=3", EventAutoScale},
		{"a scale-up with nothing limited", Limit{}, "replicas", true, "replicas 7=3", EventAutoScale},
		{"a wake while growth is refused", growth, "wake", false, "wake 7", EventAutoWake},
		{"a wake while read-only", readOnly, "wake", false, "wake 7", EventAutoWake},
		{"a wake while locked", locked, "wake", false, "", EventScheduleActionSkipped},
		{"a sleep while locked", locked, "sleep", false, "sleep 7 L1", EventAutoSleep},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newFakeWorld()
			w.wakeResult = WakeResult{Woken: []string{"a"}}
			w.schedules = []Schedule{{ID: 1, DeploymentID: 7, Action: tc.action, Replicas: 3, SleepLevel: 1, Weekdays: AllWeekdays, Minute: 21 * 60, Location: shanghai, LastFiredAt: start.Add(-time.Hour)}}
			e, c := newEvaluator(w, start)
			e.WithLimits(&fakeLimits{limit: tc.limit, grows: map[uint]bool{7: tc.grows}})
			e.Tick()
			var want []string
			if tc.order != "" {
				want = []string{tc.order}
			}
			if !slices.Equal(w.orders, want) {
				t.Fatalf("orders = %v, want %v", w.orders, want)
			}
			if !slices.Equal(w.events, []string{"7 " + tc.event}) {
				t.Fatalf("events = %v, want %s", w.events, tc.event)
			}
			if tc.event == EventScheduleActionSkipped {
				p := w.params[0]
				if p["reason_code"] != tc.limit.Code || p["action"] != tc.action || p["trigger"] != TriggerSchedule || p["schedule_id"] != uint(1) {
					t.Fatalf("params = %v", p)
				}
			}
			// The occurrence is handled: the next tick does not try again.
			c.t = c.t.Add(time.Minute)
			e.Tick()
			if len(w.events) != 1 || !w.fired[1].Equal(time.Date(2026, 12, 7, 21, 0, 0, 0, shanghai)) {
				t.Fatalf("after another tick: events %v, fired %v", w.events, w.fired[1])
			}
		})
	}
}

// A replica order whose effect cannot be read is carried out, and fails or
// succeeds as it would without a limit.
func TestAReplicaOrderWhoseEffectCannotBeReadIsCarriedOut(t *testing.T) {
	start := time.Date(2026, 12, 7, 21, 1, 0, 0, shanghai)
	w := newFakeWorld()
	w.scaleErr = errors.New("deployment gone")
	w.schedules = []Schedule{{ID: 1, DeploymentID: 7, Action: "replicas", Replicas: 3, Weekdays: AllWeekdays, Minute: 21 * 60, Location: shanghai, LastFiredAt: start.Add(-time.Hour)}}
	e, _ := newEvaluator(w, start)
	e.WithLimits(&fakeLimits{limit: Limit{Limited: true, Code: "ACME_OVER_QUOTA"}, readErr: errors.New("deployment gone")})
	e.Tick()
	if !slices.Equal(w.orders, []string{"replicas 7=3"}) || !slices.Equal(w.events, []string{"7 " + EventScheduleActionFailed}) {
		t.Fatalf("orders %v events %v", w.orders, w.events)
	}
}

// A replica order another write overtook (ErrOrderOvertaken) is carried out
// once more, judged against the limit again: a count that was lower may be
// higher than what the other write left. Overtaken twice, it has failed.
//
//	go test ./internal/server/automation -count=1 -run '^TestAnOvertakenReplicaOrderIsJudgedAgain$'
func TestAnOvertakenReplicaOrderIsJudgedAgain(t *testing.T) {
	start := time.Date(2026, 12, 7, 21, 1, 0, 0, shanghai)
	const order = "replicas 7=3"
	growth := Limit{Limited: true, Code: "ACME_OVER_QUOTA"}
	for _, tc := range []struct {
		name   string
		limit  Limit
		judged []bool
		errs   []error
		orders []string
		event  string
	}{
		{"then lands", Limit{}, nil, []error{ErrOrderOvertaken}, []string{order, order}, EventAutoScale},
		{"then lands, still lower under a limit", growth, []bool{false, false}, []error{ErrOrderOvertaken}, []string{order, order}, EventAutoScale},
		{"then would grow under a limit", growth, []bool{false, true}, []error{ErrOrderOvertaken}, []string{order}, EventScheduleActionSkipped},
		{"overtaken again", Limit{}, nil, []error{ErrOrderOvertaken, ErrOrderOvertaken}, []string{order, order}, EventScheduleActionFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newFakeWorld()
			w.scaleErrs = tc.errs
			w.schedules = []Schedule{{ID: 1, DeploymentID: 7, Action: "replicas", Replicas: 3, Weekdays: AllWeekdays, Minute: 21 * 60, Location: shanghai, LastFiredAt: start.Add(-time.Hour)}}
			e, _ := newEvaluator(w, start)
			e.WithLimits(&fakeLimits{limit: tc.limit, judged: tc.judged})
			e.Tick()
			if !slices.Equal(w.orders, tc.orders) || !slices.Equal(w.events, []string{"7 " + tc.event}) {
				t.Fatalf("orders %v events %v, want %v and %s", w.orders, w.events, tc.orders, tc.event)
			}
			if tc.event == EventScheduleActionSkipped && w.params[0]["reason_code"] != tc.limit.Code {
				t.Fatalf("params = %v, want the limit's code", w.params[0])
			}
		})
	}
}
