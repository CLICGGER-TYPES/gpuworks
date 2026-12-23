package store

import (
	"time"

	"gorm.io/gorm"
)

// Actions a lifecycle schedule takes.
const (
	ScheduleActionSleep    = "sleep"
	ScheduleActionWake     = "wake"
	ScheduleActionReplicas = "replicas"
)

// LifecycleSchedule is one standing order of a deployment's schedule: at
// Minute (minutes after midnight) on the weekdays in Weekdays (bit 0 Sunday …
// bit 6 Saturday), in Timezone (an IANA name, "" for the server's own zone),
// sleep at SleepLevel, wake, or run Replicas replicas. Each occurrence runs
// once: LastFiredAt is the scheduled time of the newest occurrence that was
// handled, so a manual order in between is not overridden again.
//
// Ownership: tenant, from Deployment.
type LifecycleSchedule struct {
	ID           uint   `gorm:"primaryKey"`
	DeploymentID uint   `gorm:"index;not null"`
	Action       string `gorm:"size:16;not null"`
	Weekdays     int    `gorm:"not null"`
	Minute       int    `gorm:"not null"`
	Timezone     string `gorm:"size:64;not null;default:''"`
	SleepLevel   int    `gorm:"not null;default:0"`
	Replicas     int    `gorm:"not null;default:0"`
	// Role is the PD role a replicas order scales ("prefill", "decode"); empty
	// for every other order, and for a replicas order of a deployment that is
	// not PD.
	Role        string `gorm:"size:16;not null;default:''"`
	Enabled     bool   `gorm:"not null;index"`
	LastFiredAt *time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

func createLifecycleSchedules(db *gorm.DB) error {
	return db.AutoMigrate(&LifecycleSchedule{})
}

// addLifecycleScheduleRole adds the PD role a replicas order scales. An
// existing order scales no role: PD deployments could not be given one.
func addLifecycleScheduleRole(db *gorm.DB) error {
	if !db.Migrator().HasTable(&LifecycleSchedule{}) || db.Migrator().HasColumn(&LifecycleSchedule{}, "Role") {
		return nil
	}
	return db.Migrator().AddColumn(&LifecycleSchedule{}, "Role")
}

// EnabledLifecycleSchedules is every enabled schedule of an active
// deployment, for the automation to evaluate.
func (s *Store) EnabledLifecycleSchedules() ([]LifecycleSchedule, error) {
	var out []LifecycleSchedule
	err := acrossTenants(s.reader()).db.
		Joins("JOIN deployments ON deployments.id = lifecycle_schedules.deployment_id").
		Where("lifecycle_schedules.enabled = ? AND deployments.desired_state = ?", true, DeployActive).
		Order("lifecycle_schedules.id").Find(&out).Error
	return out, err
}

// CreateLifecycleSchedule adds one order to a deployment's schedule. A new
// order has not fired: its first occurrence is the next one after now.
func (s *Store) CreateLifecycleSchedule(sc *LifecycleSchedule) error {
	sc.ID = 0
	now := time.Now().UTC()
	sc.LastFiredAt = &now
	// The order is written in its deployment's tenant (ADR 0099 decision 2).
	tenant, err := deploymentTenant(s.db, sc.DeploymentID)
	if err != nil {
		return err
	}
	if err := markTenant(s.db, tenant).Create(sc).Error; err != nil {
		return err
	}
	s.publishDeployment(tenant, sc.DeploymentID, "schedule")
	return nil
}

// UpdateLifecycleSchedule rewrites one order of the schedule of a
// deployment of tenant, which the change is announced with. A
// changed time is a new order: occurrences before now do not fire.
func (s *Store) UpdateLifecycleSchedule(tenant TenantID, sc *LifecycleSchedule) error {
	now := time.Now().UTC()
	res := acrossTenants(s.db).db.Model(&LifecycleSchedule{}).Where("id = ? AND deployment_id = ?", sc.ID, sc.DeploymentID).Updates(map[string]any{
		"action": sc.Action, "weekdays": sc.Weekdays, "minute": sc.Minute, "timezone": sc.Timezone,
		"sleep_level": sc.SleepLevel, "replicas": sc.Replicas, "role": sc.Role, "enabled": sc.Enabled, "last_fired_at": now,
	})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	sc.LastFiredAt = &now
	s.publishDeployment(tenant, sc.DeploymentID, "schedule")
	return nil
}

// DeleteLifecycleSchedule removes one order of the schedule of a deployment
// of tenant.
func (s *Store) DeleteLifecycleSchedule(tenant TenantID, deploymentID, id uint) error {
	res := acrossTenants(s.db).db.Where("id = ? AND deployment_id = ?", id, deploymentID).Delete(&LifecycleSchedule{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	s.publishDeployment(tenant, deploymentID, "schedule")
	return nil
}

// ClaimLifecycleScheduleOccurrence records that the occurrence scheduled at
// at is being handled and reports whether this call recorded it: one
// conditional update, so of evaluators racing for one occurrence (two members
// across a leader change, or a late evaluation) exactly one claims it. It
// never moves the mark back.
func (s *Store) ClaimLifecycleScheduleOccurrence(id uint, at time.Time) (bool, error) {
	res := acrossTenants(s.db).db.Model(&LifecycleSchedule{}).
		Where("id = ? AND (last_fired_at IS NULL OR last_fired_at < ?)", id, at.UTC()).
		Update("last_fired_at", at.UTC())
	return res.RowsAffected > 0, res.Error
}

// indexInstanceEventKind lets the scheduling board read the newest events of
// one kind across all deployments without scanning the timeline.
func indexInstanceEventKind(db *gorm.DB) error {
	if !db.Migrator().HasTable(&InstanceEvent{}) {
		return nil
	}
	return db.Exec("CREATE INDEX IF NOT EXISTS idx_instance_events_kind_id ON instance_events(kind, id)").Error
}
