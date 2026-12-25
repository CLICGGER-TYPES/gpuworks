package store

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/placement"
)

// DeploymentEditApply is how an edit of a deployment's configuration reaches
// its instances.
type DeploymentEditApply string

const (
	// EditApplyNone writes the configuration only: running instances keep
	// the one they started with, and the next launch takes the new one.
	EditApplyNone DeploymentEditApply = "none"
	// EditApplyRolling replaces the replicas one at a time (a rolling
	// restart, RequestRollingRestart).
	EditApplyRolling DeploymentEditApply = "rolling"
	// EditApplyAll retires every instance at once (RestartDeploymentNow).
	EditApplyAll DeploymentEditApply = "all"
)

// DeploymentEdit is one edit of a deployment's configuration: the row as it
// should be afterwards, written as one change with the way it is applied.
type DeploymentEdit struct {
	// Next is the deployment with the edit applied. Only the columns an edit
	// may change (editColumnValues) are written from it; the rest of the row -
	// its identity, model, template and shape - is not an edit's to change.
	Next *Deployment
	// Requirements replace the deployment's node requirements; nil keeps them.
	Requirements nodelabel.Requirements
	Apply        DeploymentEditApply
	// Start makes a stopped deployment active in the same write.
	Start bool
	// Wake withdraws a deployment-wide sleep order in the same write, so the
	// instances an EditApplyAll starts come up awake.
	Wake bool
	// WakeRecord is the timeline entry the wake is written with, in the same
	// transaction, when Wake withdraws a sleep order (the deployment's, or an
	// instance's): naming the instances ordered to sleep before, as
	// OrderWake's entry does. A sleep's guard reads when the wake was ordered
	// from it (planning.WakesHeldBack). An empty Code writes the wake alone.
	WakeRecord WakeRecord
	// LaunchConfigChanged says the edit changes what a launch reads (a
	// restart-layer change): launch_config_changed_at is set to the time of
	// the write, so the instances created before it read as running an
	// earlier configuration until they are replaced (ADR 0128).
	LaunchConfigChanged bool
}

// EditDeployment writes an edit of a deployment read as read (with the
// requirements readReqs) and applies it, in one transaction. The edit was
// judged against what was read, so it is written only while that still holds:
// ErrStateChanged when the deployment's configuration, requirements or
// desired state moved on since, or when the apply needs an active deployment
// and it is not one. ErrNotFound when it is gone. Events are published after
// the commit. It returns how many instances the write retired: every replica
// for EditApplyAll, the failed attempts for EditApplyRolling (whose replicas
// are then replaced one at a time), none for EditApplyNone.
func (s *Store) EditDeployment(read *Deployment, readReqs nodelabel.Requirements, edit DeploymentEdit) (int, error) {
	if read == nil || edit.Next == nil || edit.Next.ID != read.ID {
		return 0, errors.New("edit deployment: next must be the deployment read")
	}
	var normalized nodelabel.Requirements
	if edit.Requirements != nil {
		var err error
		if normalized, err = nodelabel.NormalizeRequirements(edit.Requirements); err != nil {
			return 0, err
		}
	}
	id := read.ID
	wake, err := s.editWakeEntry(id, edit)
	if err != nil {
		return 0, err
	}
	// One time for the write: the configuration change and the rolling
	// restart it asks for are the same moment.
	now := time.Now().UTC()
	var tenant TenantID
	var retired []Instance
	err = s.db.Transaction(func(tx *gorm.DB) error {
		var current Deployment
		if err := acrossTenants(tx).db.First(&current, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		tenant = current.TenantID
		if !sameEditBasis(&current, read) {
			return ErrStateChanged
		}
		if !edit.Wake && edit.Next.Image != current.Image {
			if err := checkSleepImage(current.DesiredSleep, edit.Next.Image, ""); err != nil {
				return err
			}
		}
		currentReqs, err := requirementsTx(tx, id)
		if err != nil {
			return err
		}
		if !sameRequirements(currentReqs, readReqs) {
			return ErrStateChanged
		}
		// An edit that starts, wakes, adds replicas or names a unit of a
		// multi-node or PD placement the deployment does not have (more units,
		// or units moved: the running one drains and the new one would wait)
		// is new work, which a disabled tenant does not start (ADR 0100
		// decision 5); a restart it applies is refused by the restart's own
		// write below. An edit of the configuration alone, or with fewer of the
		// same units, is served.
		if edit.Start && current.State == DeployStopped || edit.Wake || max(edit.Next.Replicas, 1) > max(current.Replicas, 1) ||
			unitsAdded(current.Placement, edit.Next.Placement) {
			if err := tenantRefusalTx(tx, current.TenantID); err != nil {
				return err
			}
		}
		updates := editColumnValues(edit.Next)
		if edit.Start && current.State == DeployStopped {
			updates["desired_state"] = string(DeployActive)
		}
		if edit.Wake {
			updates["desired_sleep"] = 0
		}
		if edit.LaunchConfigChanged {
			updates["launch_config_changed_at"] = now
		}
		if err := acrossTenants(tx).db.Model(&Deployment{}).Where("id = ?", id).Updates(updates).Error; err != nil {
			return err
		}
		if edit.Requirements != nil {
			if err := acrossTenants(tx).db.Where("deployment_id = ?", id).Delete(&DeploymentNodeRequirement{}).Error; err != nil {
				return err
			}
			if rows := requirementRows(id, normalized); len(rows) > 0 {
				if err := markTenant(tx, current.TenantID).Create(&rows).Error; err != nil {
					return err
				}
			}
		}
		if edit.Wake {
			var insts []Instance
			if err := acrossTenants(tx).db.Where("deployment_id = ?", id).Find(&insts).Error; err != nil {
				return err
			}
			ordered := current.DesiredSleep > 0 || slices.ContainsFunc(insts, func(in Instance) bool { return in.SleepIntent() > 0 })
			if err := writeSleepIntent(tx, insts, 0, "", false); err != nil {
				return err
			}
			if ordered && wake.code != "" {
				wake.ev = InstanceEvent{DeploymentID: id}
				if err := addEventTo(tx, current.TenantID, &wake.ev, wake.kind, wake.code, wake.params); err != nil {
					return err
				}
			}
		}
		switch edit.Apply {
		case EditApplyRolling:
			_, retired, err = requestRollingRestartTx(tx, id, now)
		case EditApplyAll:
			_, retired, err = restartDeploymentNowTx(tx, id)
		case EditApplyNone, "":
		default:
			err = errors.New("edit deployment: unknown apply " + string(edit.Apply))
		}
		return err
	})
	if err != nil {
		return 0, err
	}
	s.announceTransition(retired, proto.InstRemoving, deploymentRestartMessage)
	if wake.ev.ID != 0 {
		if wake.ev.Kind == EventKindSchedule {
			s.scheduleEvents.Add(1)
		}
		s.observe(wake.ev, wake.cards)
	}
	s.publishDeployment(tenant, id, "edit")
	if edit.Requirements != nil {
		s.publishDeployment(tenant, id, DeploymentChangeRequirements)
	}
	return len(retired), nil
}

// editWake is the timeline entry of an edit's wake, prepared before its
// transaction as OrderWake prepares its own: the instances under a sleep
// order then, and the cards they hold. ev is the row once written.
type editWake struct {
	code, kind string
	params     map[string]any
	cards      []EventCard
	ev         InstanceEvent
}

// editWakeEntry prepares the entry of edit's wake (DeploymentEdit.WakeRecord);
// none when the edit does not wake or names no entry. It reads which
// instances are under a sleep order before the edit's transaction, without
// the order lock: a sleep committed in between is woken by the edit but not
// named in the entry. That errs the safe way - the guard finds no order for
// that instance and counts its wake from its first sighting, holding a sleep
// back longer, never shorter.
func (s *Store) editWakeEntry(id uint, edit DeploymentEdit) (editWake, error) {
	rec := edit.WakeRecord
	if !edit.Wake || rec.Code == "" {
		return editWake{}, nil
	}
	insts, err := s.InstancesForDeployment(id)
	if err != nil {
		return editWake{}, err
	}
	uuids := []string{}
	for i := range insts {
		if insts[i].SleepIntent() > 0 {
			uuids = append(uuids, insts[i].UUID)
		}
	}
	params := maps.Clone(rec.Params)
	if params == nil {
		params = map[string]any{}
	}
	params["instances"] = uuids
	w := editWake{code: rec.Code}
	w.params, w.cards = s.schedulingPlacement(rec.Code, "", params)
	kind, ok := SchedulingEventKind(rec.Code)
	if !ok {
		kind = EventKindAutomation
	}
	w.kind = kind
	return w, nil
}

// editColumnValues are next's values of the columns an edit writes, keyed as
// GORM updates them.
func editColumnValues(next *Deployment) map[string]any {
	return map[string]any{
		"name":         next.Name,
		"quick_params": next.QuickParams, "extra_args": next.ExtraArgs, "generated_task_args": next.GeneratedTaskArgs, "container_overrides": next.ContainerOverrides,
		"image": next.Image, "template_snapshot": next.CatalogSelectionSnapshot, "template_deviated": next.TemplateDeviated,
		"sleepable": next.Sleepable, "VRAMLimitBytes": next.VRAMLimitBytes, "partition_backend": next.PartitionBackend,
		"placement": next.Placement, "node_id": next.NodeID,
		"replicas": next.Replicas, "routing_policy": next.RoutingPolicy,
		"health_check": next.HealthCheck, "health_check_threshold_sec": next.HealthCheckThresholdSec,
		"tokenize_disabled": next.TokenizeDisabled, "priority_scheduling": next.PriorityScheduling, "start_timeout_sec": next.StartTimeoutSec,
		"placement_strategy": next.PlacementStrategy, "cpu_limit_millis": next.CPULimitMillis, "memory_limit_bytes": next.MemoryLimitBytes,
	}
}

// sameEditBasis reports whether current still is the deployment an edit read:
// the same configuration (every column an edit writes, and the identity it
// was judged against) and the same desired state. Columns the controller
// keeps moving - a rolling restart's progress, the sleep level - are not part
// of it, so an edit is not refused for them.
func sameEditBasis(current, read *Deployment) bool {
	if !maps.Equal(editColumnValues(current), editColumnValues(read)) {
		return false
	}
	return current.State == read.State && current.ModelID == read.ModelID && current.TemplateID == read.TemplateID &&
		current.TemplateSpecSource == read.TemplateSpecSource && current.TemplateSpecName == read.TemplateSpecName &&
		current.Engine == read.Engine && current.ServedName == read.ServedName &&
		current.NNodes == read.NNodes && current.NodeIDs == read.NodeIDs && current.SaveToStorageID == read.SaveToStorageID &&
		current.MasterAddr == read.MasterAddr && current.MasterPort == read.MasterPort
}

func requirementsTx(tx *gorm.DB, id uint) (nodelabel.Requirements, error) {
	var rows []DeploymentNodeRequirement
	if err := acrossTenants(tx).db.Where("deployment_id = ?", id).Order("key, value").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := nodelabel.Requirements{}
	for _, row := range rows {
		out[row.Key] = append(out[row.Key], row.Value)
	}
	return out, nil
}

// sameRequirements compares two requirement sets as sets: the order a key's
// values were read in does not matter.
func sameRequirements(a, b nodelabel.Requirements) bool {
	if len(a) != len(b) {
		return false
	}
	for key, values := range a {
		other, ok := b[key]
		if !ok || len(values) != len(other) {
			return false
		}
		left, right := slices.Clone(values), slices.Clone(other)
		slices.Sort(left)
		slices.Sort(right)
		if !slices.Equal(left, right) {
			return false
		}
	}
	return true
}

// unitsAdded reports whether next names a unit of a multi-node or PD
// placement that current does not: a unit counts with its role and its
// shape (rank nodes and effective cards, the cards in any order),
// so a moved unit is an added one and a reordered one is not. A next
// placement that cannot be read, and differs from current, counts as adding
// (the tenant's state is then read, never assumed).
func unitsAdded(current, next string) bool {
	if next == current {
		return false
	}
	nextKeys, ok := unitKeys(next)
	if !ok {
		return true
	}
	have, _ := unitKeys(current)
	held := map[string]int{}
	for _, key := range have {
		held[key]++
	}
	for _, key := range nextKeys {
		if held[key] == 0 {
			return true
		}
		held[key]--
	}
	return false
}

// unitKeys are the units a stored placement names, each as its role and its
// encoded shape; false when it cannot be read.
func unitKeys(raw string) ([]string, bool) {
	if raw == "" || raw == "null" {
		return nil, true
	}
	var doc placement.Document
	if json.Unmarshal([]byte(raw), &doc) != nil {
		return nil, false
	}
	var keys []string
	inherited := placement.StoredCardIndexes(doc.Pinned())
	for _, unit := range doc.Units {
		keys = append(keys, "|"+unit.ReplicaShapeKey(inherited))
	}
	if doc.PD != nil {
		for role, r := range doc.PD.Roles {
			for _, unit := range r.Units {
				keys = append(keys, role+"|"+unit.ShapeKey())
			}
		}
	}
	return keys, true
}
