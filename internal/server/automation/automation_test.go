package automation

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeWorld is the automation's view of the platform: schedules, idle sleep
// settings, waiting wakes and the gateway's request clock, and a record of
// every order given. Orders can be made to fail.
type fakeWorld struct {
	schedules []Schedule
	waits     []WaitingWake

	sleepErr   error
	wakeResult WakeResult
	wakeErr    error
	scaleErr   error
	scaleErrs  []error           // the answers of the next replica orders, before scaleErr
	fits       map[uint][]string // WakeWaiting answers these as woken
	readErr    error
	pendingErr error

	orders []string
	events []string
	params []map[string]any
	fired  map[uint]time.Time
	// claimErr fails every claim of an occurrence.
	claimErr error
	// raced are occurrences another evaluator claims after this one read
	// the schedules and before its own claim, by schedule.
	raced map[uint]time.Time
	ended [][]string
	held  []bool
	// awakeInsts are a deployment's awake instances, which a sleep of the whole
	// deployment names (none: the sleep is of the deployment as a whole);
	// waking, those whose wake has not landed, which a sleep holds back as
	// the adapter's guard does (planning.OrderSleep).
	awakeInsts, waking map[uint][]string
}

func newFakeWorld() *fakeWorld {
	return &fakeWorld{fits: map[uint][]string{}, fired: map[uint]time.Time{}}
}

func (w *fakeWorld) Schedules() ([]Schedule, error) {
	if w.readErr != nil {
		return nil, w.readErr
	}
	out := append([]Schedule(nil), w.schedules...)
	for i := range out {
		if at, ok := w.fired[out[i].ID]; ok {
			out[i].LastFiredAt = at
		}
	}
	return out, nil
}
func (w *fakeWorld) WaitingWakes() ([]WaitingWake, error) { return w.waits, w.readErr }
func (w *fakeWorld) PendingScheduledSleeps(schedules []Schedule, now time.Time, catchUp time.Duration) ([]PendingScheduledSleep, error) {
	if w.pendingErr != nil {
		return nil, w.pendingErr
	}
	if w.readErr != nil {
		return nil, w.readErr
	}
	var out []PendingScheduledSleep
	for _, s := range schedules {
		if s.Action != "sleep" || s.LastFiredAt.IsZero() {
			continue
		}
		latest, ok := s.LatestOccurrence(now)
		if !ok || !s.LastFiredAt.Equal(latest) {
			continue
		}
		if age := now.Sub(latest); age < 0 || age > catchUp {
			continue
		}
		scheduledAt := latest.UTC().Format(time.RFC3339)
		var sawAutoSleep, wholeSlept, terminated bool
		slept := map[string]bool{}
		for i, ev := range w.events {
			p := w.params[i]
			if p["trigger"] != TriggerSchedule || p["schedule_id"] != s.ID || p["scheduled_at"] != scheduledAt {
				continue
			}
			code := strings.TrimPrefix(ev, fmt.Sprintf("%d ", s.DeploymentID))
			switch code {
			case EventScheduleActionSkipped, EventScheduleActionFailed:
				terminated = true
			case EventAutoSleep:
				sawAutoSleep = true
				insts, _ := p["instances"].([]string)
				if len(insts) == 0 {
					wholeSlept = true
				} else {
					for _, u := range insts {
						slept[u] = true
					}
				}
			}
		}
		if terminated || wholeSlept {
			continue
		}
		if !sawAutoSleep {
			out = append(out, PendingScheduledSleep{ScheduleID: s.ID, At: latest})
			continue
		}
		var remaining []string
		for _, u := range w.awakeInsts[s.DeploymentID] {
			if !slept[u] {
				remaining = append(remaining, u)
			}
		}
		if len(remaining) > 0 {
			out = append(out, PendingScheduledSleep{ScheduleID: s.ID, At: latest, Instances: remaining})
		}
	}
	return out, nil
}
func (w *fakeWorld) Sleep(id uint, level int, held bool, instances []string, record map[string]any) (SleepResult, error) {
	order := fmt.Sprintf("sleep %d L%d", id, level)
	if instances != nil {
		order += " " + strings.Join(instances, ",")
	}
	w.orders = append(w.orders, order)
	w.held = append(w.held, held)
	if level == LevelAuto {
		// The platform's choice, as the adapter makes it with room in host memory.
		level = 1
	}
	if w.sleepErr != nil {
		return SleepResult{}, w.sleepErr
	}
	named := instances
	if named == nil {
		named = w.awakeInsts[id]
	}
	var slept, back []string
	for _, in := range named {
		if slices.Contains(w.waking[id], in) {
			back = append(back, in)
		} else {
			slept = append(slept, in)
		}
	}
	if len(back) > 0 && len(slept) == 0 {
		return SleepResult{}, refusedForLanding
	}
	result := SleepResult{Level: level}
	if len(back) > 0 {
		result.Slept, result.HeldBack = slept, back
	} else if instances != nil {
		result.Slept = instances
	}
	if record != nil && (instances == nil || len(result.Slept) > 0) {
		recorded := copyParams(record)
		if result.Slept != nil {
			recorded["instances"] = result.Slept
		}
		w.Record(id, EventAutoSleep, recorded)
	}
	return result, nil
}
func (w *fakeWorld) Wake(id uint, held bool, record map[string]any) (WakeResult, error) {
	// A schedule's wake is held: it wakes every sleeper, held or not.
	order := fmt.Sprintf("wake %d", id)
	if !held {
		order += " (request)"
	}
	w.orders = append(w.orders, order)
	if w.wakeErr == nil {
		w.recordWake(id, record, w.wakeResult.Woken)
	}
	return w.wakeResult, w.wakeErr
}
func (w *fakeWorld) WakeWaiting(id uint, instances []string, record map[string]any) ([]string, error) {
	w.orders = append(w.orders, fmt.Sprintf("wake-waiting %d %v", id, instances))
	w.recordWake(id, record, w.fits[id])
	return w.fits[id], nil
}

// recordWake is the AUTO_WAKE entry the adapter writes with a wake order
// that woke instances, the automation's params and the instances woken.
func (w *fakeWorld) recordWake(id uint, record map[string]any, woken []string) {
	if len(woken) == 0 {
		return
	}
	params := copyParams(record)
	params["instances"] = woken
	w.Record(id, EventAutoWake, params)
}
func (w *fakeWorld) EndWaiting(id uint, instances []string) error {
	w.ended = append(w.ended, instances)
	return nil
}
func (w *fakeWorld) ScaleReplicas(id uint, role string, n int) error {
	if role != "" {
		w.orders = append(w.orders, fmt.Sprintf("replicas %d %s=%d", id, role, n))
	} else {
		w.orders = append(w.orders, fmt.Sprintf("replicas %d=%d", id, n))
	}
	if len(w.scaleErrs) > 0 {
		err := w.scaleErrs[0]
		w.scaleErrs = w.scaleErrs[1:]
		return err
	}
	return w.scaleErr
}
func (w *fakeWorld) ClaimOccurrence(id uint, at time.Time) (bool, error) {
	if w.claimErr != nil {
		return false, w.claimErr
	}
	if other, ok := w.raced[id]; ok && other.After(w.fired[id]) {
		w.fired[id] = other
	}
	if !at.After(w.fired[id]) {
		return false, nil
	}
	w.fired[id] = at
	return true, nil
}
func (w *fakeWorld) Record(id uint, code string, params map[string]any) {
	w.events = append(w.events, fmt.Sprintf("%d %s", id, code))
	w.params = append(w.params, params)
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newEvaluator(w *fakeWorld, start time.Time) (*Evaluator, *clock) {
	c := &clock{t: start}
	e := New(w, w, nil)
	e.now = c.now
	return e, c
}

var shanghai = time.FixedZone("Asia/Shanghai", 8*3600)

func weekday(days ...time.Weekday) int {
	mask := 0
	for _, d := range days {
		mask |= 1 << int(d)
	}
	return mask
}

func TestLatestOccurrenceHonoursWeekdaysAndTheZone(t *testing.T) {
	s := Schedule{Weekdays: weekday(time.Monday, time.Friday), Minute: 21 * 60, Location: shanghai}
	// Wednesday 2026-10-28 10:00 in Shanghai: the latest is Monday 21:00.
	now := time.Date(2026, 10, 28, 10, 0, 0, 0, shanghai)
	at, ok := s.LatestOccurrence(now)
	if !ok || !at.Equal(time.Date(2026, 10, 26, 21, 0, 0, 0, shanghai)) {
		t.Fatalf("latest = %v %v", at, ok)
	}
	// Friday 21:00 exactly is its own occurrence.
	now = time.Date(2026, 10, 30, 21, 0, 0, 0, shanghai)
	if at, ok := s.LatestOccurrence(now); !ok || !at.Equal(now) {
		t.Fatalf("at the minute = %v %v", at, ok)
	}
	// The same instant seen from UTC gives the same occurrence.
	if at, _ := s.LatestOccurrence(now.UTC()); !at.Equal(now) {
		t.Fatalf("zone of now leaked into the schedule: %v", at)
	}
	if _, ok := (Schedule{Minute: 60, Location: shanghai}).LatestOccurrence(now); ok {
		t.Fatal("a schedule with no weekday named an occurrence")
	}
	occ := s.Occurrences(time.Date(2026, 10, 26, 0, 0, 0, 0, shanghai), time.Date(2026, 11, 2, 23, 0, 0, 0, shanghai))
	if len(occ) != 3 || occ[0].Weekday() != time.Monday || occ[1].Weekday() != time.Friday || occ[2].Weekday() != time.Monday {
		t.Fatalf("occurrences = %v", occ)
	}
}

// An occurrence runs once; a manual order made after it is not overridden on
// the next tick; the next occurrence runs again.
func TestAScheduledOrderRunsOncePerOccurrence(t *testing.T) {
	w := newFakeWorld()
	start := time.Date(2026, 10, 26, 20, 59, 0, 0, shanghai)
	w.schedules = []Schedule{{ID: 1, DeploymentID: 7, Action: "sleep", SleepLevel: 2, Weekdays: AllWeekdays, Minute: 21 * 60, Location: shanghai, LastFiredAt: start.Add(-time.Hour)}}
	e, c := newEvaluator(w, start)
	e.Tick()
	if len(w.orders) != 0 {
		t.Fatalf("ordered before the minute: %v", w.orders)
	}
	c.t = start.Add(2 * time.Minute)
	e.Tick()
	e.Tick()
	c.t = c.t.Add(time.Hour)
	e.Tick()
	if !slices.Equal(w.orders, []string{"sleep 7 L2"}) || !slices.Equal(w.held, []bool{true}) {
		t.Fatalf("orders = %v held = %v, want one held sleep (a request does not undo a schedule)", w.orders, w.held)
	}
	if !slices.Equal(w.events, []string{"7 AUTO_SLEEP"}) || w.params[0]["trigger"] != TriggerSchedule || w.params[0]["schedule_id"] != uint(1) {
		t.Fatalf("events = %v %v", w.events, w.params)
	}
	c.t = start.Add(24*time.Hour + 2*time.Minute)
	e.Tick()
	if len(w.orders) != 2 {
		t.Fatalf("next day's occurrence did not run: %v", w.orders)
	}
}

// A server that was down across an occurrence runs it when it starts, if the
// occurrence is recent enough; an older one is only marked handled.
func TestAMissedOccurrenceRunsOnlyWithinTheCatchUpWindow(t *testing.T) {
	w := newFakeWorld()
	monday := time.Date(2026, 10, 26, 8, 50, 0, 0, shanghai)
	w.schedules = []Schedule{{ID: 1, DeploymentID: 7, Action: "wake", Weekdays: AllWeekdays, Minute: 8*60 + 50, Location: shanghai, LastFiredAt: monday.Add(-24 * time.Hour)}}
	w.wakeResult = WakeResult{Woken: []string{"a"}}
	e, _ := newEvaluator(w, monday.Add(3*time.Hour))
	e.Tick()
	if !slices.Equal(w.orders, []string{"wake 7"}) {
		t.Fatalf("missed occurrence 3h ago = %v", w.orders)
	}

	w = newFakeWorld()
	w.schedules = []Schedule{{ID: 1, DeploymentID: 7, Action: "wake", Weekdays: AllWeekdays, Minute: 8*60 + 50, Location: shanghai, LastFiredAt: monday.Add(-24 * time.Hour)}}
	e, _ = newEvaluator(w, monday.Add(13*time.Hour))
	e.Tick()
	if len(w.orders) != 0 || !w.fired[1].Equal(monday) {
		t.Fatalf("stale occurrence: orders %v fired %v", w.orders, w.fired[1])
	}
}

// Two orders of one deployment due at once (the server was down across both)
// run oldest first, so the newer one stands.
func TestDueOrdersRunOldestFirst(t *testing.T) {
	w := newFakeWorld()
	day := time.Date(2026, 10, 26, 0, 0, 0, 0, shanghai)
	w.schedules = []Schedule{
		{ID: 1, DeploymentID: 7, Action: "wake", Weekdays: AllWeekdays, Minute: 9 * 60, Location: shanghai, LastFiredAt: day},
		{ID: 2, DeploymentID: 7, Action: "sleep", SleepLevel: 1, Weekdays: AllWeekdays, Minute: 8 * 60, Location: shanghai, LastFiredAt: day},
	}
	e, _ := newEvaluator(w, day.Add(10*time.Hour))
	e.Tick()
	if !slices.Equal(w.orders, []string{"sleep 7 L1", "wake 7"}) {
		t.Fatalf("orders = %v", w.orders)
	}
}

// A failed order is recorded with its reason and code, and not retried on the
// next tick.
func TestAFailedScheduledOrderIsRecordedOnce(t *testing.T) {
	w := newFakeWorld()
	start := time.Date(2026, 10, 26, 21, 1, 0, 0, shanghai)
	w.schedules = []Schedule{{ID: 3, DeploymentID: 9, Action: "sleep", SleepLevel: 1, Weekdays: AllWeekdays, Minute: 21 * 60, Location: shanghai, LastFiredAt: start.Add(-time.Hour)}}
	w.sleepErr = codedErr{code: "SLEEP_HOST_MEMORY_INSUFFICIENT"}
	e, _ := newEvaluator(w, start)
	e.Tick()
	e.Tick()
	if len(w.orders) != 1 || !slices.Equal(w.events, []string{"9 SCHEDULE_ACTION_FAILED"}) {
		t.Fatalf("orders %v events %v", w.orders, w.events)
	}
	if p := w.params[0]; p["reason_code"] != "SLEEP_HOST_MEMORY_INSUFFICIENT" || p["action"] != "sleep" {
		t.Fatalf("failure params = %v", p)
	}
}

// An occurrence is claimed before its order is carried out. One another
// evaluator claimed (another member's, across a leader change mid-action)
// is not carried out again, and one whose claim cannot be written waits for
// the next tick instead of running unclaimed.
func TestAnOccurrenceIsCarriedOutOnlyByTheEvaluatorThatClaimedIt(t *testing.T) {
	start := time.Date(2026, 10, 26, 21, 1, 0, 0, shanghai)
	occurrence := time.Date(2026, 10, 26, 21, 0, 0, 0, shanghai)
	schedule := Schedule{ID: 4, DeploymentID: 9, Action: "sleep", SleepLevel: 1, Weekdays: AllWeekdays, Minute: 21 * 60, Location: shanghai, LastFiredAt: start.Add(-time.Hour)}

	w := newFakeWorld()
	w.schedules = []Schedule{schedule}
	w.raced = map[uint]time.Time{4: occurrence} // claimed elsewhere after this evaluator read the row
	e, _ := newEvaluator(w, start)
	e.Tick()
	if len(w.orders) != 0 || len(w.events) != 0 {
		t.Fatalf("an occurrence claimed elsewhere ran again: orders %v events %v", w.orders, w.events)
	}

	w = newFakeWorld()
	w.schedules = []Schedule{schedule}
	w.claimErr = errors.New("database is locked")
	e, _ = newEvaluator(w, start)
	e.Tick()
	if len(w.orders) != 0 || len(w.events) != 0 {
		t.Fatalf("an unclaimed occurrence ran: orders %v events %v", w.orders, w.events)
	}
	w.claimErr = nil
	e.Tick()
	if !slices.Equal(w.orders, []string{"sleep 9 L1"}) || !w.fired[4].Equal(occurrence) {
		t.Fatalf("after the claim succeeds: orders %v fired %v", w.orders, w.fired[4])
	}
}

// A scheduled wake that does not fit leaves the rest waiting, and says so.
func TestAScheduledWakeThatDoesNotFitWaits(t *testing.T) {
	w := newFakeWorld()
	start := time.Date(2026, 10, 26, 9, 0, 30, 0, shanghai)
	w.schedules = []Schedule{{ID: 1, DeploymentID: 7, Action: "wake", Weekdays: AllWeekdays, Minute: 9 * 60, Location: shanghai, LastFiredAt: start.Add(-time.Hour)}}
	w.wakeResult = WakeResult{Woken: []string{"a"}, Waiting: []string{"b"}}
	e, _ := newEvaluator(w, start)
	e.Tick()
	if !slices.Equal(w.events, []string{"7 AUTO_WAKE", "7 WAKE_WAITING"}) {
		t.Fatalf("events = %v", w.events)
	}
}

func TestAScheduledReplicaCountIsApplied(t *testing.T) {
	w := newFakeWorld()
	start := time.Date(2026, 10, 26, 9, 0, 30, 0, shanghai)
	w.schedules = []Schedule{{ID: 1, DeploymentID: 7, Action: "replicas", Replicas: 4, Weekdays: AllWeekdays, Minute: 9 * 60, Location: shanghai, LastFiredAt: start.Add(-time.Hour)}}
	e, _ := newEvaluator(w, start)
	e.Tick()
	if !slices.Equal(w.orders, []string{"replicas 7=4"}) || !slices.Equal(w.events, []string{"7 AUTO_SCALE"}) {
		t.Fatalf("orders %v events %v", w.orders, w.events)
	}
}

// An order cut short because another member's leadership term has begun
// (ErrOrderCut: the nodes it picked were refused as a stale scheduling
// generation) is not recorded as failed, and the claimed occurrence is not
// carried out again (GWKS-785).
func TestAScheduledOrderCutByANewTermIsNotRecordedAsFailed(t *testing.T) {
	w := newFakeWorld()
	start := time.Date(2026, 10, 26, 9, 0, 30, 0, shanghai)
	w.schedules = []Schedule{{ID: 1, DeploymentID: 7, Action: "replicas", Replicas: 4, Weekdays: AllWeekdays, Minute: 9 * 60, Location: shanghai, LastFiredAt: start.Add(-time.Hour)}}
	w.scaleErr = fmt.Errorf("%w: scheduling generation changed", ErrOrderCut)
	e, _ := newEvaluator(w, start)
	e.Tick()
	e.Tick()
	if !slices.Equal(w.orders, []string{"replicas 7=4"}) || len(w.events) != 0 {
		t.Fatalf("orders %v events %v, want the order once and no event", w.orders, w.events)
	}
}

// A PD deployment's replicas order names its role: the count goes to that
// role, the timeline event carries the role, and a refusal is recorded with
// the role and its code.
func TestAScheduledPDRoleCountIsAppliedAndFailuresNameTheRole(t *testing.T) {
	w := newFakeWorld()
	start := time.Date(2026, 10, 26, 9, 0, 30, 0, shanghai)
	fired := start.Add(-time.Hour)
	w.schedules = []Schedule{
		{ID: 1, DeploymentID: 7, Action: "replicas", Replicas: 4, Role: "decode", Weekdays: AllWeekdays, Minute: 9 * 60, Location: shanghai, LastFiredAt: fired},
		{ID: 2, DeploymentID: 7, Action: "replicas", Replicas: 0, Role: "prefill", Weekdays: AllWeekdays, Minute: 9 * 60, Location: shanghai, LastFiredAt: fired},
	}
	e, _ := newEvaluator(w, start)
	e.Tick()
	if !slices.Equal(w.orders, []string{"replicas 7 decode=4", "replicas 7 prefill=0"}) || !slices.Equal(w.events, []string{"7 AUTO_SCALE", "7 AUTO_SCALE"}) {
		t.Fatalf("orders %v events %v", w.orders, w.events)
	}
	if w.params[0]["role"] != "decode" || w.params[0]["replicas"] != 4 || w.params[1]["role"] != "prefill" || w.params[1]["replicas"] != 0 {
		t.Fatalf("params = %v", w.params)
	}

	failing := newFakeWorld()
	failing.scaleErr = codedError{code: "PD_ROLE_UNITS_EMPTY", msg: "the decode role needs at least one instance"}
	failing.schedules = []Schedule{{ID: 3, DeploymentID: 7, Action: "replicas", Replicas: 0, Role: "decode", Weekdays: AllWeekdays, Minute: 9 * 60, Location: shanghai, LastFiredAt: fired}}
	e, _ = newEvaluator(failing, start)
	e.Tick()
	if !slices.Equal(failing.events, []string{"7 SCHEDULE_ACTION_FAILED"}) {
		t.Fatalf("events = %v", failing.events)
	}
	p := failing.params[0]
	if p["role"] != "decode" || p["action"] != "replicas" || p["reason_code"] != "PD_ROLE_UNITS_EMPTY" || p["trigger"] != TriggerSchedule {
		t.Fatalf("failure params = %v", p)
	}
	// Handled, not retried every tick.
	e.Tick()
	if len(failing.orders) != 1 {
		t.Fatalf("a failed order was retried: %v", failing.orders)
	}
}

type codedError struct{ code, msg string }

func (e codedError) Error() string { return e.msg }
func (e codedError) Code() string  { return e.code }

// A replicas order of a deployment that is not PD names no role.
func TestAScheduledReplicaCountOfANonPDDeploymentCarriesNoRole(t *testing.T) {
	w := newFakeWorld()
	start := time.Date(2026, 10, 26, 9, 0, 30, 0, shanghai)
	w.schedules = []Schedule{{ID: 1, DeploymentID: 7, Action: "replicas", Replicas: 2, Weekdays: AllWeekdays, Minute: 9 * 60, Location: shanghai, LastFiredAt: start.Add(-time.Hour)}}
	e, _ := newEvaluator(w, start)
	e.Tick()
	if _, has := w.params[0]["role"]; has {
		t.Fatalf("params = %v", w.params[0])
	}
}

// A waiting wake wakes what fits, and gives up after the wait limit.
func TestAWaitingWakeWakesWhenItFitsAndGivesUpInTime(t *testing.T) {
	w := newFakeWorld()
	start := time.Date(2026, 10, 26, 10, 0, 0, 0, shanghai)
	w.waits = []WaitingWake{{DeploymentID: 4, Instances: []string{"x", "y"}, Since: start}}
	e, c := newEvaluator(w, start.Add(time.Minute))
	e.Tick()
	if len(w.events) != 0 {
		t.Fatalf("nothing fits yet, events = %v", w.events)
	}
	w.fits[4] = []string{"x"}
	e.Tick()
	if !slices.Equal(w.events, []string{"4 AUTO_WAKE"}) || w.params[0]["trigger"] != TriggerWakeWaiting {
		t.Fatalf("events %v params %v", w.events, w.params)
	}
	w.waits[0].Instances = []string{"y"}
	w.fits[4] = nil
	c.t = start.Add(DefaultWakeWaitLimit)
	e.Tick()
	if len(w.ended) != 1 || !slices.Equal(w.ended[0], []string{"y"}) || w.events[len(w.events)-1] != "4 WAKE_WAIT_TIMEOUT" {
		t.Fatalf("ended %v events %v", w.ended, w.events)
	}
}

// A read that fails skips that part of the tick and changes nothing.
func TestAFailedReadChangesNothing(t *testing.T) {
	w := newFakeWorld()
	w.readErr = errors.New("database is locked")
	w.schedules = []Schedule{{ID: 1, DeploymentID: 7, Action: "sleep", SleepLevel: 2, Weekdays: AllWeekdays, Minute: 0, Location: shanghai}}
	e, _ := newEvaluator(w, time.Date(2026, 10, 26, 10, 0, 0, 0, shanghai))
	e.Tick()
	if len(w.orders) != 0 || len(w.events) != 0 {
		t.Fatalf("orders %v events %v", w.orders, w.events)
	}
}

type codedErr struct{ code string }

func (e codedErr) Error() string { return "refused: " + e.code }
func (e codedErr) Code() string  { return e.code }
