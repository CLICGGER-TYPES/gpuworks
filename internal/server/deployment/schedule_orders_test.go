package deployment

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var (
	_ ScheduleReader = (*store.TenantStore)(nil)
	_ ScheduleWriter = (*store.Store)(nil)
)

// scheduleFake holds one deployment and its orders, and answers what it does
// not hold as the store does, with store.ErrNotFound. readErr and writeErr
// fail every read and write.
type scheduleFake struct {
	dep               store.Deployment
	orders            []store.LifecycleSchedule
	readErr, writeErr error
	orderReads        int
	writes            []string
}

func (f *scheduleFake) Deployment(id uint) (*store.Deployment, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	if id != f.dep.ID {
		return nil, store.ErrNotFound
	}
	dep := f.dep
	return &dep, nil
}

func (f *scheduleFake) LifecycleSchedules(deploymentID uint) ([]store.LifecycleSchedule, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	if deploymentID != f.dep.ID {
		return nil, nil
	}
	return append([]store.LifecycleSchedule(nil), f.orders...), nil
}

func (f *scheduleFake) find(deploymentID, id uint) int {
	for i, order := range f.orders {
		if order.DeploymentID == deploymentID && order.ID == id {
			return i
		}
	}
	return -1
}

func (f *scheduleFake) LifecycleSchedule(deploymentID, id uint) (*store.LifecycleSchedule, error) {
	f.orderReads++
	if f.readErr != nil {
		return nil, f.readErr
	}
	i := f.find(deploymentID, id)
	if i < 0 {
		return nil, store.ErrNotFound
	}
	order := f.orders[i]
	return &order, nil
}

func (f *scheduleFake) CreateLifecycleSchedule(order *store.LifecycleSchedule) error {
	f.writes = append(f.writes, "create")
	if f.writeErr != nil {
		return f.writeErr
	}
	order.ID = uint(len(f.orders) + 1)
	f.orders = append(f.orders, *order)
	return nil
}

func (f *scheduleFake) UpdateLifecycleSchedule(tenant store.TenantID, order *store.LifecycleSchedule) error {
	f.writes = append(f.writes, "update")
	if tenant != f.dep.TenantID {
		return fmt.Errorf("update names tenant %d, the deployment is tenant %d's", tenant, f.dep.TenantID)
	}
	if f.writeErr != nil {
		return f.writeErr
	}
	i := f.find(order.DeploymentID, order.ID)
	if i < 0 {
		return store.ErrNotFound
	}
	f.orders[i] = *order
	return nil
}

func (f *scheduleFake) DeleteLifecycleSchedule(tenant store.TenantID, deploymentID, id uint) error {
	f.writes = append(f.writes, "delete")
	if tenant != f.dep.TenantID {
		return fmt.Errorf("delete names tenant %d, the deployment is tenant %d's", tenant, f.dep.TenantID)
	}
	if f.writeErr != nil {
		return f.writeErr
	}
	i := f.find(deploymentID, id)
	if i < 0 {
		return store.ErrNotFound
	}
	f.orders = append(f.orders[:i], f.orders[i+1:]...)
	return nil
}

const scheduleTestPD = `{"pd":{"mode":"vllm-nixl","roles":{"prefill":{"units":[{"node_uuid":"n1"}]},"decode":{"units":[{"node_uuid":"n2"}]}}}}`

func scheduleInt(v int) *int { return &v }

// newScheduleFake is dep as deployment 7 with one stored wake order, 1.
func newScheduleFake(dep store.Deployment) *scheduleFake {
	dep.ID = 7
	dep.TenantID = 2
	return &scheduleFake{dep: dep, orders: []store.LifecycleSchedule{
		{ID: 1, DeploymentID: 7, Action: store.ScheduleActionWake, Weekdays: 1 << 2, Minute: 360, Enabled: true},
	}}
}

func scheduleOf(t *testing.T, f *scheduleFake) *Schedule {
	t.Helper()
	schedule, err := NewSchedules(f, f).Of(f.dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	return schedule
}

func wakeRequest() dto.LifecycleScheduleRequest {
	return dto.LifecycleScheduleRequest{Action: store.ScheduleActionWake, Weekdays: []int{1}, Time: "21:00", Timezone: "UTC"}
}

// Every refused order is a wrong request with its code and params, for a new
// order and for a replaced one, and writes nothing. A request wrong in two
// ways is refused for the first of them.
func TestARefusedScheduleOrderWritesNothing(t *testing.T) {
	sleepable := store.Deployment{Engine: "vllm", Sleepable: true, Replicas: 1}
	plain := store.Deployment{Engine: "vllm", Replicas: 1}
	pd := store.Deployment{Engine: "vllm", Sleepable: true, Replicas: 1, UnitsAuto: true, Placement: scheduleTestPD}
	field := func(name, reason string) map[string]any {
		return map[string]any{"field": name, "reason": reason}
	}
	roleField := func(reason string) map[string]any {
		return map[string]any{"field": "role", "reason": reason, "roles": []string{"decode", "prefill"}}
	}
	const (
		badDay   = "days are 0 (Sunday) to 6 (Saturday)"
		badTime  = "use HH:MM, 00:00 to 23:59"
		badLevel = "a sleep order sleeps at level 1 or 2"
		noLevel  = "only a sleep order sets a level"
		noCount  = "only a replicas order sets a replica count"
	)
	type request = dto.LifecycleScheduleRequest
	replicas := func(count *int, role string) func(*request) {
		return func(r *request) { r.Action, r.Replicas, r.Role = store.ScheduleActionReplicas, count, role }
	}
	sleep := func(level *int) func(*request) {
		return func(r *request) { r.Action, r.SleepLevel = store.ScheduleActionSleep, level }
	}
	for _, tc := range []struct {
		name   string
		dep    store.Deployment
		edit   func(*request)
		code   string
		params map[string]any
	}{
		{"role on a wake", sleepable, func(r *request) { r.Role = "decode" }, messages.ErrorScheduleInvalid, field("role", "only a replicas order names a role")},
		{"role before weekdays", sleepable, func(r *request) { r.Role, r.Weekdays = "decode", nil }, messages.ErrorScheduleInvalid, field("role", "only a replicas order names a role")},
		{"no weekday", sleepable, func(r *request) { r.Weekdays = nil }, messages.ErrorScheduleInvalid, field("weekdays", "name at least one day")},
		{"weekday 7", sleepable, func(r *request) { r.Weekdays = []int{7} }, messages.ErrorScheduleInvalid, field("weekdays", badDay)},
		{"weekday -1", sleepable, func(r *request) { r.Weekdays = []int{-1} }, messages.ErrorScheduleInvalid, field("weekdays", badDay)},
		{"weekday twice", sleepable, func(r *request) { r.Weekdays = []int{2, 2} }, messages.ErrorScheduleInvalid, field("weekdays", "a day is named twice")},
		{"weekdays before time", sleepable, func(r *request) { r.Weekdays, r.Time = []int{7}, "" }, messages.ErrorScheduleInvalid, field("weekdays", badDay)},
		{"time without a leading zero", sleepable, func(r *request) { r.Time = "9:00" }, messages.ErrorScheduleInvalid, field("time", badTime)},
		{"time 24:00", sleepable, func(r *request) { r.Time = "24:00" }, messages.ErrorScheduleInvalid, field("time", badTime)},
		{"minute 60", sleepable, func(r *request) { r.Time = "12:60" }, messages.ErrorScheduleInvalid, field("time", badTime)},
		{"time before time zone", sleepable, func(r *request) { r.Time, r.Timezone = "", "Mars/Base" }, messages.ErrorScheduleInvalid, field("time", badTime)},
		{"unknown time zone", sleepable, func(r *request) { r.Timezone = " Mars/Base " }, messages.ErrorScheduleTimezoneUnknown, map[string]any{"timezone": "Mars/Base"}},
		{"time zone before action", sleepable, func(r *request) { r.Timezone, r.Action = "Mars/Base", "stop" }, messages.ErrorScheduleTimezoneUnknown, map[string]any{"timezone": "Mars/Base"}},
		{"unknown action", sleepable, func(r *request) { r.Action = "stop" }, messages.ErrorScheduleInvalid, field("action", "an order is sleep, wake or replicas")},
		{"replica count on a wake", sleepable, func(r *request) { r.Replicas = scheduleInt(2) }, messages.ErrorScheduleInvalid, field("replicas", noCount)},
		{"replica count before sleep eligibility", plain, func(r *request) { r.Replicas = scheduleInt(2) }, messages.ErrorScheduleInvalid, field("replicas", noCount)},
		{"wake without sleep mode", plain, func(*request) {}, messages.ErrorSleepNotEnabled, map[string]any{"engine": "vllm"}},
		{"sleep eligibility before level", plain, sleep(nil), messages.ErrorSleepNotEnabled, map[string]any{"engine": "vllm"}},
		{"engine that cannot sleep", store.Deployment{Engine: "no-such-engine", Sleepable: true}, sleep(scheduleInt(1)), messages.ErrorSleepEngineUnsupported, map[string]any{"engine": "no-such-engine"}},
		{"level on a wake", sleepable, func(r *request) { r.SleepLevel = scheduleInt(1) }, messages.ErrorScheduleInvalid, field("sleep_level", noLevel)},
		{"sleep without a level", sleepable, sleep(nil), messages.ErrorScheduleInvalid, field("sleep_level", badLevel)},
		{"sleep at level 3", sleepable, sleep(scheduleInt(3)), messages.ErrorScheduleInvalid, field("sleep_level", badLevel)},
		{"level on a replicas order", plain, func(r *request) { r.Action, r.SleepLevel = store.ScheduleActionReplicas, scheduleInt(1) }, messages.ErrorScheduleInvalid, field("sleep_level", noLevel)},
		{"role of a deployment that is not PD", plain, replicas(scheduleInt(2), "decode"), messages.ErrorScheduleInvalid, field("role", "only a PD deployment's order names a role")},
		{"PD without a role", pd, replicas(scheduleInt(2), ""), messages.ErrorScheduleInvalid, roleField("a PD deployment's order names the role it scales")},
		{"placed by hand", store.Deployment{Engine: "vllm", NNodes: 2}, replicas(scheduleInt(2), ""), messages.ErrorScheduleReplicasManualPlacement, nil},
		{"no replica count", plain, replicas(nil, ""), messages.ErrorScheduleInvalid, field("replicas", "a replica count is 1 to 1024")},
		{"0 replicas", plain, replicas(scheduleInt(0), ""), messages.ErrorScheduleInvalid, field("replicas", "a replica count is 1 to 1024")},
		{"1025 replicas", plain, replicas(scheduleInt(1025), ""), messages.ErrorScheduleInvalid, field("replicas", "a replica count is 1 to 1024")},
		{"33 prefills", pd, replicas(scheduleInt(33), "prefill"), messages.ErrorScheduleInvalid, field("replicas", "a replica count is 0 to 32")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newScheduleFake(tc.dep)
			schedule := scheduleOf(t, f)
			order, err := schedule.Order(1)
			if err != nil {
				t.Fatal(err)
			}
			req := wakeRequest()
			tc.edit(&req)
			for name, write := range map[string]func(dto.LifecycleScheduleRequest) (*store.LifecycleSchedule, error){"create": schedule.Create, "replace": order.Replace} {
				row, err := write(req)
				var product *messages.ProductError
				if row != nil || KindOf(err) != KindInvalid || !errors.As(err, &product) {
					t.Fatalf("%s = %+v, %v (kind %d); want a wrong request", name, row, err, KindOf(err))
				}
				if product.Code() != tc.code || !reflect.DeepEqual(product.Params(), tc.params) {
					t.Fatalf("%s refused with %s %v, want %s %v", name, product.Code(), product.Params(), tc.code, tc.params)
				}
			}
			if len(f.writes) != 0 {
				t.Fatalf("a refused order reached the writer: %v", f.writes)
			}
		})
	}
}

// An accepted order is stored as asked: enabled unless it says otherwise,
// its days as a bitmask, its time in minutes, its names trimmed.
func TestAScheduleOrderIsStoredAsAsked(t *testing.T) {
	f := newScheduleFake(store.Deployment{Engine: "vllm", Sleepable: true, UnitsAuto: true, Placement: scheduleTestPD})
	schedule := scheduleOf(t, f)

	created, err := schedule.Create(dto.LifecycleScheduleRequest{Action: store.ScheduleActionReplicas, Weekdays: []int{0, 6}, Time: " 07:05 ", Timezone: " UTC ", Replicas: scheduleInt(0), Role: " prefill "})
	if err != nil {
		t.Fatal(err)
	}
	want := store.LifecycleSchedule{ID: 2, DeploymentID: 7, Action: store.ScheduleActionReplicas, Weekdays: 1 | 1<<6, Minute: 425, Timezone: "UTC", Role: "prefill", Enabled: true}
	if !reflect.DeepEqual(*created, want) {
		t.Fatalf("created = %+v, want %+v", *created, want)
	}

	order, err := schedule.Order(2)
	if err != nil {
		t.Fatal(err)
	}
	disabled := false
	replaced, err := order.Replace(dto.LifecycleScheduleRequest{Action: store.ScheduleActionSleep, Weekdays: []int{1}, Time: "21:00", SleepLevel: scheduleInt(2), Enabled: &disabled})
	if err != nil {
		t.Fatal(err)
	}
	want = store.LifecycleSchedule{ID: 2, DeploymentID: 7, Action: store.ScheduleActionSleep, Weekdays: 1 << 1, Minute: 21 * 60, SleepLevel: 2}
	if !reflect.DeepEqual(*replaced, want) {
		t.Fatalf("replaced = %+v, want %+v", *replaced, want)
	}
	rows, err := schedule.List()
	if err != nil || len(rows) != 2 || !reflect.DeepEqual(rows[1], want) {
		t.Fatalf("list = %+v, %v", rows, err)
	}

	reads := f.orderReads
	if err := schedule.Delete(2); err != nil {
		t.Fatal(err)
	}
	if f.orderReads != reads {
		t.Fatal("a delete read the order first")
	}
	if rows, err := schedule.List(); err != nil || len(rows) != 1 || rows[0].ID != 1 {
		t.Fatalf("list after delete = %+v, %v", rows, err)
	}
}

// A deployment or order that cannot be read is not found, whatever the
// reason; the cause stays readable.
func TestAScheduleThatCannotBeReadIsNotFound(t *testing.T) {
	f := newScheduleFake(store.Deployment{Engine: "vllm", Sleepable: true})
	disk := errors.New("disk I/O error")
	refused := func(what string, err, cause error) {
		t.Helper()
		if KindOf(err) != KindNotFound || !errors.Is(err, cause) {
			t.Fatalf("%s = %v (kind %d), want not found for %v", what, err, KindOf(err), cause)
		}
	}
	_, err := NewSchedules(f, f).Of(8)
	refused("missing deployment", err, store.ErrNotFound)
	schedule := scheduleOf(t, f)
	_, err = schedule.Order(9)
	refused("missing order", err, store.ErrNotFound)

	f.readErr = disk
	_, err = NewSchedules(f, f).Of(7)
	refused("unreadable deployment", err, disk)
	_, err = schedule.Order(1)
	refused("unreadable order", err, disk)
	if _, err := schedule.List(); KindOf(err) != KindInternal || !errors.Is(err, disk) {
		t.Fatalf("unreadable list = %v (kind %d), want internal", err, KindOf(err))
	}
	if len(f.writes) != 0 {
		t.Fatalf("writes = %v", f.writes)
	}
}

// An order gone by the time it is written is not found; any other failed
// write is the server's own. A create names no order, so it never answers
// not found: a deployment deleted under it is the server's failure too.
func TestAFailedScheduleWriteNamesItsKind(t *testing.T) {
	disk := errors.New("disk I/O error")
	for _, tc := range []struct {
		name            string
		err             error
		create, rewrite Kind
	}{
		{"gone", store.ErrNotFound, KindInternal, KindNotFound},
		{"store failure", disk, KindInternal, KindInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newScheduleFake(store.Deployment{Engine: "vllm", Sleepable: true})
			schedule := scheduleOf(t, f)
			order, err := schedule.Order(1)
			if err != nil {
				t.Fatal(err)
			}
			f.writeErr = tc.err
			created, createErr := schedule.Create(wakeRequest())
			replaced, replaceErr := order.Replace(wakeRequest())
			if created != nil || replaced != nil {
				t.Fatalf("failed writes answered rows: %+v, %+v", created, replaced)
			}
			for _, got := range []struct {
				what string
				err  error
				kind Kind
			}{{"create", createErr, tc.create}, {"replace", replaceErr, tc.rewrite}, {"delete", schedule.Delete(1), tc.rewrite}} {
				if KindOf(got.err) != got.kind || !errors.Is(got.err, tc.err) {
					t.Fatalf("%s = %v (kind %d), want kind %d for %v", got.what, got.err, KindOf(got.err), got.kind, tc.err)
				}
			}
			if !reflect.DeepEqual(f.writes, []string{"create", "update", "delete"}) {
				t.Fatalf("writes = %v", f.writes)
			}
		})
	}
}
