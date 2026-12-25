package store

import (
	"encoding/json"
	"errors"
	"slices"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
)

// Sleep intent lives on each instance: its desired state's DesiredSleep is
// what the controller pushes and the gateway routes by. A deployment-wide
// order writes every live instance's and records the level on the deployment
// (deployments.desired_sleep: "the deployment as a whole is under a sleep
// order", which new instances start with); an order for some instances writes
// only theirs.

// rollbackSleepIntent rolls back the failed order an instance reported, when
// the order is still the one standing: the instance's own intent goes back to
// the level it is actually at, and a deployment-wide order at that level is
// withdrawn, so its new instances do not start asleep. A multi-node leader's
// report rolls back its generation's followers too: they take no order of
// their own and sleep or wake only with the leader's engine, so their intent
// must follow the leader's or the ledger and the gateway read the replica as
// asleep while it is awake (and the reverse). The other replicas' intents
// stay: a sleep that failed on one does not wake the rest. An order made after
// the agent started is left untouched.
// legacySleepRollbackWithoutGen matches a sleep failure report from an agent
// that predates proto.CapSleepOrderGen (SleepGen == 0) by target level alone.
//
// compat: until v26.12
func legacySleepRollbackWithoutGen(st proto.InstanceStatus) bool {
	return st.SleepGen == 0
}

func rollbackSleepIntent(tx *gorm.DB, inst *Instance, st proto.InstanceStatus) (bool, error) {
	if st.Phase != proto.PhaseSleep || st.Message == "" || st.SleepTarget == nil || *st.SleepTarget == st.SleepLevel {
		return false, nil
	}
	target := *st.SleepTarget
	rolled := false
	var current Instance
	if err := acrossTenants(tx).db.First(&current, inst.ID).Error; err == nil {
		if !legacySleepRollbackWithoutGen(st) && current.DesiredStateJSON != "" && current.DesiredSleepGen != st.SleepGen {
			// Failure answers a superseded sleep/wake order; ignore it.
			return false, nil
		}
		if current.SleepIntent() == target {
			ranks := []Instance{current}
			if current.NNodes > 1 && current.DistGroup != "" && !current.Headless {
				var followers []Instance
				if err := acrossTenants(tx).db.Where("deployment_id = ? AND dist_group = ? AND dist_attempt = ? AND headless = ?",
					current.DeploymentID, current.DistGroup, current.DistAttempt, true).Find(&followers).Error; err != nil {
					return false, err
				}
				ranks = append(ranks, followers...)
			}
			for i := range ranks {
				if ranks[i].DesiredStateJSON == "" || ranks[i].SleepIntent() != target {
					continue
				}
				if !legacySleepRollbackWithoutGen(st) && ranks[i].DesiredSleepGen != st.SleepGen {
					continue
				}
				if err := rewriteDesiredState(tx, &ranks[i], func(spec *proto.InstanceDesiredState) bool {
					spec.DesiredSleep = st.SleepLevel
					spec.SleepGen = ranks[i].DesiredSleepGen
					return true
				}); err != nil {
					return false, err
				}
				// Rolled back awake, it is no longer asleep, held or not.
				if st.SleepLevel == 0 && ranks[i].SleepHeld {
					if err := acrossTenants(tx).db.Model(&Instance{}).Where("id = ?", ranks[i].ID).Update("sleep_held", false).Error; err != nil {
						return false, err
					}
				}
			}
			rolled = true
		}
	}
	var dep Deployment
	if err := acrossTenants(tx).db.First(&dep, inst.DeploymentID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return rolled, nil
		}
		return false, err
	}
	if dep.DesiredSleep != target {
		return rolled, nil
	}
	if err := acrossTenants(tx).db.Model(&Deployment{}).Where("id = ? AND desired_sleep = ?", dep.ID, target).Update("desired_sleep", st.SleepLevel).Error; err != nil {
		return false, err
	}
	return true, nil
}

// HoldsSleepIntent reports whether an instance takes sleep orders: it fills
// its replica (proto.InstanceFillsReplica) and has a desired state.
func HoldsSleepIntent(in *Instance) bool {
	return proto.InstanceFillsReplica(in.State) && in.DesiredStateJSON != ""
}

// writeSleepIntent rewrites the sleep intent of the instances that hold one,
// inside a transaction. A new order supersedes a wake that was waiting for
// room: a wake has been admitted, or the instance is told to sleep again. A
// wake (level 0) lifts the hold of every instance it names, a held sleep
// holds the ones it puts to sleep, and a sleep that is not held leaves each
// instance's hold as it was (Instance.SleepHeld).
func writeSleepIntent(tx *gorm.DB, insts []Instance, level int, mode string, held bool) error {
	if level == proto.SleepLevelL2 {
		for i := range insts {
			in := &insts[i]
			if HoldsSleepIntent(in) {
				if err := checkSleepImage(level, in.SleepImage(), in.ImageDigestID); err != nil {
					return err
				}
			}
		}
	}
	if err := writeSleepHeld(tx, insts, level, held); err != nil {
		return err
	}
	var waiting []uint
	for i := range insts {
		if insts[i].WakeWaitingSince != nil {
			waiting = append(waiting, insts[i].ID)
		}
	}
	if len(waiting) > 0 {
		if err := acrossTenants(tx).db.Model(&Instance{}).Where("id IN ?", waiting).Update("wake_waiting_since", nil).Error; err != nil {
			return err
		}
	}
	// Multi-node ranks of one replica share the same generation when ordered
	// together so every follower's DesiredSleepGen matches its leader's
	// ObservedSleepGen.
	type distKey struct {
		group   string
		attempt int
	}
	groupMaxGen := map[distKey]uint64{}
	for i := range insts {
		if !HoldsSleepIntent(&insts[i]) || insts[i].DistGroup == "" {
			continue
		}
		k := distKey{group: insts[i].DistGroup, attempt: insts[i].DistAttempt}
		if insts[i].DesiredSleepGen > groupMaxGen[k] {
			groupMaxGen[k] = insts[i].DesiredSleepGen
		}
	}
	for i := range insts {
		if !HoldsSleepIntent(&insts[i]) {
			continue
		}
		spec, err := insts[i].DesiredState()
		if err != nil {
			return err
		}
		if spec.DesiredSleep == level && (mode == "" || spec.SleepMode == mode) {
			continue
		}
		levelChanged := spec.DesiredSleep != level
		spec.DesiredSleep = level
		if mode != "" {
			spec.SleepMode = mode
		}
		nextGen := insts[i].DesiredSleepGen
		if levelChanged {
			base := max(insts[i].DesiredSleepGen, spec.SleepGen)
			if insts[i].DistGroup != "" {
				base = max(base, groupMaxGen[distKey{group: insts[i].DistGroup, attempt: insts[i].DistAttempt}])
			}
			nextGen = base + 1
			spec.SleepGen = nextGen
		}
		raw, err := json.Marshal(spec)
		if err != nil {
			return err
		}
		updates := map[string]any{"spec": string(raw)}
		if levelChanged {
			updates["desired_sleep_gen"] = nextGen
		}
		if err := acrossTenants(tx).db.Model(&Instance{}).Where("id = ?", insts[i].ID).Updates(updates).Error; err != nil {
			return err
		}
		insts[i].DesiredStateJSON = string(raw)
		if levelChanged {
			insts[i].DesiredSleepGen = nextGen
		}
	}
	return nil
}

// writeSleepHeld is writeSleepIntent's change to the instances' holds.
func writeSleepHeld(tx *gorm.DB, insts []Instance, level int, held bool) error {
	if level > 0 && !held {
		return nil
	}
	hold := level > 0
	var ids []uint
	for i := range insts {
		if insts[i].SleepHeld == hold || hold && !HoldsSleepIntent(&insts[i]) {
			continue
		}
		ids = append(ids, insts[i].ID)
		insts[i].SleepHeld = hold
	}
	if len(ids) == 0 {
		return nil
	}
	return acrossTenants(tx).db.Model(&Instance{}).Where("id IN ?", ids).Update("sleep_held", hold).Error
}

// stampDeploymentSleep starts a new instance under its deployment's standing
// sleep order: the level the deployment as a whole is ordered to, read in the
// transaction that inserts the row. An order committed after the caller built
// the desired state therefore still reaches the instance, and one committed
// after the insert rewrites it with the others. That includes a wake: a
// deployment no longer under a sleep order starts its new instances awake,
// whatever level the caller read before the wake was committed. A
// deployment-wide sleep is held, so an instance started under one is held
// too, and one started awake is not.
func stampDeploymentSleep(tx *gorm.DB, in *Instance) error {
	if in.DeploymentID == 0 || in.DesiredStateJSON == "" {
		return nil
	}
	var dep Deployment
	if err := acrossTenants(tx).db.Select("desired_sleep").First(&dep, in.DeploymentID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	if dep.DesiredSleep == proto.SleepLevelL2 {
		if err := checkSleepImage(dep.DesiredSleep, in.SleepImage(), in.ImageDigestID); err != nil {
			return err
		}
	}
	in.SleepHeld = dep.DesiredSleep > 0
	if in.SleepIntent() == dep.DesiredSleep && (dep.DesiredSleep == 0 || in.DesiredSleepGen > 0) {
		return nil
	}
	spec, err := in.DesiredState()
	if err != nil {
		return err
	}
	spec.DesiredSleep = dep.DesiredSleep
	if dep.DesiredSleep > 0 && in.DesiredSleepGen == 0 {
		in.DesiredSleepGen = max(spec.SleepGen, 1)
		spec.SleepGen = in.DesiredSleepGen
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	in.DesiredStateJSON = string(raw)
	return nil
}

// SetDeploymentSleep sets the deployment-wide sleep level and every live
// instance's intent to it, and triggers reconcile. Level 0 is the
// deployment-wide wake.
func (s *Store) SetDeploymentSleep(id uint, level int) error {
	return s.OrderDeploymentSleep(id, level, "")
}

// OrderDeploymentSleep records a deployment-wide sleep order: the level on the
// deployment and, on every live instance, the level and pause mode (an empty
// mode keeps each instance's), atomically. Only an operator or a schedule
// orders a whole deployment to sleep, so the sleep holds every instance it
// puts to sleep, and a deployment-wide wake lifts every instance's hold
// (Instance.SleepHeld).
func (s *Store) OrderDeploymentSleep(id uint, level int, mode string) error {
	var tenant TenantID
	err := s.db.Transaction(func(tx *gorm.DB) (err error) {
		tenant, err = orderDeploymentSleep(tx, id, level, mode)
		return err
	})
	if err == nil {
		s.publishDeployment(tenant, id, "sleep")
	}
	return err
}

// orderDeploymentSleep is OrderDeploymentSleep's write, in tx; it answers the
// deployment's tenant.
func orderDeploymentSleep(tx *gorm.DB, id uint, level int, mode string) (TenantID, error) {
	if level == proto.SleepLevelL2 {
		var current Deployment
		if err := acrossTenants(tx).db.Select("image").First(&current, id).Error; err != nil {
			return 0, err
		}
		if err := checkSleepImage(level, current.Image, ""); err != nil {
			return 0, err
		}
	}
	tenant, result := updateReturningTenant[Deployment](acrossTenants(tx).db.Model(&Deployment{}).Where("id = ?", id), map[string]any{"desired_sleep": level})
	if result.Error != nil {
		return 0, result.Error
	}
	var insts []Instance
	if err := acrossTenants(tx).db.Where("deployment_id = ?", id).Find(&insts).Error; err != nil {
		return 0, err
	}
	return tenant, writeSleepIntent(tx, insts, level, mode, true)
}

// OrderInstancesSleep records a sleep (level > 0) or wake (level 0) order for
// some of a deployment's instances that is not held: the platform's sleep, or
// a wake. A sleep leaves the deployment-wide level alone: the deployment as a
// whole is not under that order. A wake withdraws a deployment-wide sleep
// order, since the deployment is no longer wholly under it; its other
// sleepers keep their own intent and hold.
func (s *Store) OrderInstancesSleep(depID uint, uuids []string, level int, mode string) error {
	return s.OrderInstancesSleepHeld(depID, uuids, level, mode, false)
}

// OrderInstancesSleepHeld is OrderInstancesSleep that also says whether the
// sleep is held (an operator's or a schedule's): a held sleep holds exactly
// the instances named, a wake lifts exactly their holds, and a sleep that is
// not held leaves every hold as it was, so the platform putting a replica to
// sleep neither lifts nor sets an operator's hold (Instance.SleepHeld).
func (s *Store) OrderInstancesSleepHeld(depID uint, uuids []string, level int, mode string, held bool) error {
	var tenant TenantID
	err := s.db.Transaction(func(tx *gorm.DB) (err error) {
		tenant, err = orderInstancesSleep(tx, depID, uuids, level, mode, held, false)
		return err
	})
	if err == nil {
		s.publishInstancesSleep(tenant, depID, uuids)
	}
	return err
}

// orderInstancesSleep is OrderInstancesSleepHeld's write, in tx. When
// requireSleepIntent is set (yield groups), every named recipient must still
// hold a sleep intent: a yield that races a replica leaving cannot put the
// other holders to sleep and leave this one awake. It answers the instances'
// tenant, 0 when none is named.
func orderInstancesSleep(tx *gorm.DB, depID uint, uuids []string, level int, mode string, held, requireSleepIntent bool) (TenantID, error) {
	if level == 0 {
		if err := acrossTenants(tx).db.Model(&Deployment{}).Where("id = ?", depID).Update("desired_sleep", 0).Error; err != nil {
			return 0, err
		}
	}
	var insts []Instance
	if err := acrossTenants(tx).db.Where("deployment_id = ? AND uuid IN ?", depID, uuids).Find(&insts).Error; err != nil {
		return 0, err
	}
	if requireSleepIntent {
		byUUID := make(map[string]Instance, len(insts))
		for i := range insts {
			byUUID[insts[i].UUID] = insts[i]
		}
		ordered := make([]Instance, 0, len(uuids))
		for _, uuid := range uuids {
			in, ok := byUUID[uuid]
			if !ok || !HoldsSleepIntent(&in) {
				return 0, ErrNotFound
			}
			ordered = append(ordered, in)
		}
		insts = ordered
	} else if len(insts) != len(uuids) {
		return 0, ErrNotFound
	}
	var tenant TenantID
	if len(insts) > 0 {
		tenant = insts[0].TenantID
	}
	return tenant, writeSleepIntent(tx, insts, level, mode, held)
}

// publishInstancesSleep announces an order written on the named instances of
// tenant's deployment depID.
func (s *Store) publishInstancesSleep(tenant TenantID, depID uint, uuids []string) {
	for _, uuid := range uuids {
		s.publishOwned(tenant, "instance", uuid, "desired-state")
	}
	s.publishDeployment(tenant, depID, "sleep")
}

// LatestWakeOrderAt is when the newest wake order among the deployment's
// events since since was given for one of the instances: an operator's
// (WAKE_ORDERED) or the automation's (AUTO_WAKE), naming one of uuids or no
// instance at all (the whole deployment). ok is false when none says so in
// that time. It reads the deployment's events of those two codes, newest
// first, a page at most (DeploymentEventsByCode), skipping a row whose data
// does not parse: asked only for an instance whose wake has not landed
// (planning.WakesHeldBack).
func (s *Store) LatestWakeOrderAt(depID uint, uuids []string, since time.Time) (time.Time, bool, error) {
	rows, err := s.DeploymentEventsByCode(depID, WakeOrderEventCodes(), latestWakeOrderPage)
	if err != nil {
		return time.Time{}, false, err
	}
	named := make(map[string]bool, len(uuids))
	for _, uuid := range uuids {
		named[uuid] = true
	}
	for _, row := range rows {
		if row.CreatedAt.Before(since) {
			// Newest first: the rest are older still.
			break
		}
		var params struct {
			Instances []string `json:"instances"`
		}
		if json.Unmarshal([]byte(row.Data), &params) != nil {
			// Historical rows hold free text: they name no instance a
			// reader can tell, and are not read as a wake of the whole
			// deployment.
			continue
		}
		if len(params.Instances) == 0 || slices.ContainsFunc(params.Instances, func(uuid string) bool { return named[uuid] }) {
			return row.CreatedAt.UTC(), true, nil
		}
	}
	return time.Time{}, false, nil
}

// latestWakeOrderPage bounds the events LatestWakeOrderAt reads.
const latestWakeOrderPage = 50
