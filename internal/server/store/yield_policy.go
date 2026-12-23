package store

import (
	"database/sql"
	"slices"
	"sync"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// Policy is the deployment's yield policy as its columns state it,
// normalized; the policy a row from before the columns reads as is never.
func (d *Deployment) Policy() yieldpolicy.Policy {
	return yieldpolicy.Policy{
		Yield: d.YieldPolicy, IdleSec: d.IdleSec, SleepLevel: d.SleepLevelPref,
		MaxServeSec: d.MaxServeSec, Unfinished: d.Unfinished, UnfinishedWaitSec: d.UnfinishedWaitSec, HoldMaxSec: d.HoldMaxSec,
	}.Normalize()
}

// SetPolicy states p in the deployment's columns (not saved), normalized.
func (d *Deployment) SetPolicy(p yieldpolicy.Policy) {
	p = p.Normalize()
	d.YieldPolicy, d.IdleSec, d.SleepLevelPref = p.Yield, p.IdleSec, p.SleepLevel
	d.MaxServeSec, d.Unfinished, d.UnfinishedWaitSec, d.HoldMaxSec = p.MaxServeSec, p.Unfinished, p.UnfinishedWaitSec, p.HoldMaxSec
}

// yieldPolicyColumns are the columns of the yield policy, for a read that
// selects only some of a deployment's.
var yieldPolicyColumns = []string{
	"yield_policy", "idle_sec", "sleep_level_pref", "max_serve_sec", "unfinished", "unfinished_wait_sec", "hold_max_sec",
}

// SetDeploymentYieldPolicy stores the deployment's yield policy, normalized.
func (s *Store) SetDeploymentYieldPolicy(id uint, p yieldpolicy.Policy) error {
	p = p.Normalize()
	tenant, res := updateReturningTenant[Deployment](acrossTenants(s.db).db.Model(&Deployment{}).Where("id = ?", id), map[string]any{
		"yield_policy": p.Yield, "idle_sec": p.IdleSec, "sleep_level_pref": p.SleepLevel,
		"max_serve_sec": p.MaxServeSec, "unfinished": p.Unfinished, "unfinished_wait_sec": p.UnfinishedWaitSec, "hold_max_sec": p.HoldMaxSec,
	})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	s.publishDeployment(tenant, id, "yield-policy")
	return nil
}

// SharingDeployments are the active deployments that share cards by yield
// policy: every policy but never. The residency arbiter reads only these, and
// placement reads them on every node it plans, so the rows are kept until
// the bus reports a deployment change or sharingTTL passes, whichever is
// first; the copy handed out is the caller's.
//
// Looking again is not reading again. The arbiter's tick is longer than
// sharingTTL and the bus reports a change of any deployment, so nearly every
// look of a running fleet comes after one or the other, and with thousands
// of sharing deployments reading and decoding their rows each time is the
// cost of the loop. A look reads which deployments share and the version of
// each (updated_at as stored, which every write the store makes to a
// deployment sets; compared for being the same, never for order) and reads
// the rows only when that differs from what it keeps, or when the rows are
// older than sharingMaxAge. The look is a read-only transaction: it commits
// nothing, so a read route that plans from it stays one (ADR 0147 decision
// 3 B).
func (s *Store) SharingDeployments() ([]Deployment, error) {
	var generation uint64
	if s.Bus != nil {
		generation = s.Bus.Generation("deployment")
	}
	c := &s.sharing
	c.mu.Lock()
	defer c.mu.Unlock()
	now := elapsedClock()
	if c.ok && c.generation == generation && now.Sub(c.at) < sharingTTL {
		return slices.Clone(c.rows), nil
	}
	var out []Deployment
	var versions []deploymentVersionRow
	kept := false
	err := s.reader().Transaction(func(tx *gorm.DB) error {
		query, args := sharingDeploymentVersionsQuery()
		if err := acrossTenants(tx).db.Raw(query, args...).Scan(&versions).Error; err != nil {
			return err
		}
		if c.ok && now.Sub(c.read) < sharingMaxAge && slices.Equal(versions, c.versions) {
			kept = true
			return nil
		}
		where, args := sharingDeploymentWhere()
		return acrossTenants(tx).db.Model(&Deployment{}).Where(where, args...).Order("id").Find(&out).Error
	}, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	if kept {
		c.generation, c.at = generation, now
		return slices.Clone(c.rows), nil
	}
	c.rows, c.versions, c.generation, c.at, c.read, c.ok = out, versions, generation, now, now, true
	return slices.Clone(out), nil
}

// sharingDeploymentWhere is the condition, on deployments, of a deployment
// that shares cards by yield policy: active, and of any policy but never.
func sharingDeploymentWhere() (string, []any) {
	return "deployments.desired_state = ? AND deployments.yield_policy NOT IN ?", []any{DeployActive, []string{"", yieldpolicy.Never}}
}

// sharingTTL bounds how long SharingDeployments keeps its rows even with no
// deployment change reported: a write that published nothing is seen this
// late at most.
const sharingTTL = 5 * time.Second

// sharingMaxAge bounds how long SharingDeployments keeps rows whose versions
// have not moved before reading them again all the same: a write that set no
// updated_at (a migration's) is seen this late at most.
const sharingMaxAge = 5 * time.Minute

// sharingCache is SharingDeployments' copy of its rows: the versions they
// were read at, the bus generation and time of the last look (at), and when
// the rows themselves were read (read).
type sharingCache struct {
	mu         sync.Mutex
	rows       []Deployment
	versions   []deploymentVersionRow
	generation uint64
	at, read   time.Time
	ok         bool
}

// deploymentVersionRow is a row of sharingDeploymentVersionsQuery.
type deploymentVersionRow struct {
	ID      uint
	Updated string
}

// deploymentServiceColumns are the columns migrations 182 and 186 added to
// deployments and 189 dropped, once the yield policy columns said the same:
// the old idle sleep (after how long, at which level) and the service level.
type deploymentServiceColumns struct {
	IdleSleepAfterSec int    `gorm:"not null;default:0"`
	IdleSleepLevel    int    `gorm:"not null;default:2"`
	ServiceLevel      string `gorm:"size:16;not null;default:'resident'"`
}

func (deploymentServiceColumns) TableName() string { return "deployments" }

// addDeploymentIdleSleep adds the per-deployment idle sleep setting. An
// existing deployment keeps idle sleep off, as a new one does.
func addDeploymentIdleSleep(db *gorm.DB) error {
	if !db.Migrator().HasTable(&Deployment{}) {
		return nil
	}
	for _, column := range []string{"IdleSleepAfterSec", "IdleSleepLevel"} {
		if db.Migrator().HasColumn(&deploymentServiceColumns{}, column) {
			continue
		}
		if err := db.Migrator().AddColumn(&deploymentServiceColumns{}, column); err != nil {
			return err
		}
	}
	return nil
}

// presetColumns are what migration 189 writes for each service level: the
// preset's parameters as they were when the migration was written (the
// defaults of package yieldpolicy may change later; a migration may not).
var presetColumns = []struct {
	level                                  string
	yield                                  string
	idleSec, minServeSec, waitSec, holdSec int
	unfinished, sleepLevel                 string
}{
	{"resident", "never", 0, 0, 0, 0, "", ""},
	{"online", "idle", 300, 0, 0, 120, "", "auto"},
	{"shared", "timeslice", 60, 120, 30, 600, "wait", "auto"},
	{"offline", "anytime", 0, 0, 0, 1800, "abort", "auto"},
}

// deploymentYieldColumns are the yield policy columns as migration 189 added
// them; 190 dropped auto_sleep and min_serve_sec.
type deploymentYieldColumns struct {
	YieldPolicy       string `gorm:"size:16;not null;default:'never'"`
	AutoSleep         bool   `gorm:"not null;default:false"`
	IdleSec           int    `gorm:"not null;default:0"`
	SleepLevelPref    string `gorm:"size:8;not null;default:''"`
	MinServeSec       int    `gorm:"not null;default:0"`
	Unfinished        string `gorm:"size:16;not null;default:''"`
	UnfinishedWaitSec int    `gorm:"not null;default:0"`
	HoldMaxSec        int    `gorm:"not null;default:0"`
}

func (deploymentYieldColumns) TableName() string { return "deployments" }
