package deployment

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ScheduleReader reads a deployment and its schedule in the caller's tenant;
// *store.TenantStore is one.
type ScheduleReader interface {
	Deployment(id uint) (*store.Deployment, error)
	LifecycleSchedules(deploymentID uint) ([]store.LifecycleSchedule, error)
	LifecycleSchedule(deploymentID, id uint) (*store.LifecycleSchedule, error)
}

// ScheduleWriter writes the orders of a deployment's schedule; *store.Store
// is one. It does not check the tenant: a deployment reaches it only after
// the ScheduleReader found it.
type ScheduleWriter interface {
	CreateLifecycleSchedule(order *store.LifecycleSchedule) error
	UpdateLifecycleSchedule(order *store.LifecycleSchedule) error
	DeleteLifecycleSchedule(deploymentID, id uint) error
}

// Schedules is the use cases of deployments' schedules: the orders given in
// advance that the automation carries out. They need the store alone, so
// they are not part of Service, whose dependencies reach the agents.
type Schedules struct {
	read  ScheduleReader
	write ScheduleWriter
}

// NewSchedules is the schedule use cases over a tenant's reads and the
// store's writes.
func NewSchedules(read ScheduleReader, write ScheduleWriter) *Schedules {
	return &Schedules{read: read, write: write}
}

// DeploymentSchedule is the schedule of one deployment that was found.
type DeploymentSchedule struct {
	s   *Schedules
	dep *store.Deployment
}

// Of finds the deployment whose schedule is read or written. Any failure to
// read it is KindNotFound.
func (s *Schedules) Of(deploymentID uint) (*DeploymentSchedule, error) {
	dep, err := s.read.Deployment(deploymentID)
	if err != nil {
		return nil, notFound(err)
	}
	return &DeploymentSchedule{s: s, dep: dep}, nil
}

// List is the deployment's orders in creation order.
func (d *DeploymentSchedule) List() ([]store.LifecycleSchedule, error) {
	rows, err := d.s.read.LifecycleSchedules(d.dep.ID)
	if err != nil {
		return nil, internal(err)
	}
	return rows, nil
}

// Create validates req and adds it to the schedule as a new order.
func (d *DeploymentSchedule) Create(req dto.LifecycleScheduleRequest) (*store.LifecycleSchedule, error) {
	row, err := scheduleFromRequest(d.dep, req)
	if err != nil {
		return nil, err
	}
	if err := d.s.write.CreateLifecycleSchedule(row); err != nil {
		return nil, internal(err)
	}
	return row, nil
}

// ScheduledOrder is one order of a schedule that was found.
type ScheduledOrder struct {
	schedule *DeploymentSchedule
	id       uint
}

// Order finds one order of the schedule, so a caller can answer that it does
// not exist before it reads what would replace it. Any failure to read it is
// KindNotFound.
func (d *DeploymentSchedule) Order(id uint) (*ScheduledOrder, error) {
	if _, err := d.s.read.LifecycleSchedule(d.dep.ID, id); err != nil {
		return nil, notFound(err)
	}
	return &ScheduledOrder{schedule: d, id: id}, nil
}

// Replace validates req and rewrites the whole order with it, keeping its id.
func (o *ScheduledOrder) Replace(req dto.LifecycleScheduleRequest) (*store.LifecycleSchedule, error) {
	row, err := scheduleFromRequest(o.schedule.dep, req)
	if err != nil {
		return nil, err
	}
	row.ID = o.id
	if err := o.schedule.s.write.UpdateLifecycleSchedule(row); err != nil {
		return nil, scheduleWriteError(err)
	}
	return row, nil
}

// Delete removes one order of the schedule; KindNotFound when it has none
// with this id.
func (d *DeploymentSchedule) Delete(id uint) error {
	if err := d.s.write.DeleteLifecycleSchedule(d.dep.ID, id); err != nil {
		return scheduleWriteError(err)
	}
	return nil
}

// scheduleWriteError is a failed write of an existing order: the order is
// gone, or the store failed.
func scheduleWriteError(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return notFound(err)
	}
	return internal(err)
}

// scheduleFromRequest validates one schedule order for dep and returns the
// row it is stored as.
func scheduleFromRequest(dep *store.Deployment, req dto.LifecycleScheduleRequest) (*store.LifecycleSchedule, error) {
	row := &store.LifecycleSchedule{DeploymentID: dep.ID, Action: req.Action, Timezone: strings.TrimSpace(req.Timezone), Enabled: req.Enabled == nil || *req.Enabled}
	if req.Role != "" && req.Action != store.ScheduleActionReplicas {
		return nil, scheduleInvalid("role", "only a replicas order names a role")
	}
	if len(req.Weekdays) == 0 {
		return nil, scheduleInvalid("weekdays", "name at least one day")
	}
	for _, day := range req.Weekdays {
		if day < 0 || day > 6 {
			return nil, scheduleInvalid("weekdays", "days are 0 (Sunday) to 6 (Saturday)")
		}
		if row.Weekdays&(1<<day) != 0 {
			return nil, scheduleInvalid("weekdays", "a day is named twice")
		}
		row.Weekdays |= 1 << day
	}
	minute, ok := parseScheduleTime(req.Time)
	if !ok {
		return nil, scheduleInvalid("time", "use HH:MM, 00:00 to 23:59")
	}
	row.Minute = minute
	if _, err := automation.ScheduleLocation(row.Timezone); err != nil {
		return nil, invalid(productError(messages.ErrorScheduleTimezoneUnknown, "the server does not know this time zone", map[string]any{"timezone": row.Timezone}))
	}
	switch req.Action {
	case store.ScheduleActionSleep, store.ScheduleActionWake:
		if req.Replicas != nil {
			return nil, scheduleInvalid("replicas", "only a replicas order sets a replica count")
		}
		if code := planning.SleepEligibility(dep); code != "" {
			return nil, invalid(sleepRefusalError(&planning.SleepRefusal{Code: code, Params: map[string]any{"engine": dep.Engine}}))
		}
		if req.Action == store.ScheduleActionWake {
			if req.SleepLevel != nil {
				return nil, scheduleInvalid("sleep_level", "only a sleep order sets a level")
			}
			break
		}
		if req.SleepLevel == nil || (*req.SleepLevel != proto.SleepLevelL1 && *req.SleepLevel != proto.SleepLevelL2) {
			return nil, scheduleInvalid("sleep_level", "a sleep order sleeps at level 1 or 2")
		}
		row.SleepLevel = *req.SleepLevel
	case store.ScheduleActionReplicas:
		if req.SleepLevel != nil {
			return nil, scheduleInvalid("sleep_level", "only a sleep order sets a level")
		}
		role := strings.TrimSpace(req.Role)
		if err := planning.ScheduledReplicasRefusal(dep, role); err != nil {
			return nil, invalid(err)
		}
		lowest, highest := planning.ReplicaBounds(dep, role)
		if req.Replicas == nil || *req.Replicas < lowest || *req.Replicas > highest {
			return nil, scheduleInvalid("replicas", fmt.Sprintf("a replica count is %d to %d", lowest, highest))
		}
		row.Replicas = *req.Replicas
		row.Role = role
	default:
		return nil, scheduleInvalid("action", "an order is sleep, wake or replicas")
	}
	return row, nil
}

// scheduleInvalid refuses an order for what one of its fields says.
func scheduleInvalid(field, reason string) error {
	return invalid(productError(messages.ErrorScheduleInvalid, fmt.Sprintf("schedule %s: %s", field, reason), map[string]any{"field": field, "reason": reason}))
}

// parseScheduleTime reads HH:MM into minutes after midnight.
func parseScheduleTime(raw string) (int, bool) {
	hh, mm, ok := strings.Cut(strings.TrimSpace(raw), ":")
	if !ok || len(hh) != 2 || len(mm) != 2 {
		return 0, false
	}
	h, errH := strconv.Atoi(hh)
	m, errM := strconv.Atoi(mm)
	if errH != nil || errM != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}
