package store

import (
	"errors"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/agentupgrade/upgrademodel"
)

var ErrAgentUpgradeConflict = errors.New("another agent upgrade batch still has nodes queued")
var ErrAgentUpgradeRequestChanged = errors.New("idempotency key was used for a different upgrade request")

// AgentUpgradeRun retains user intent and immutable target artifacts. Counts
// and the aggregate state are derived from its items.
//
// Ownership: platform.
type AgentUpgradeRun struct {
	ID                 uint `gorm:"primaryKey"`
	RequestedBy        string
	CreatedAt          time.Time
	IdempotencyKey     string `gorm:"uniqueIndex;size:128"`
	RequestFingerprint string `gorm:"size:64"`
	TargetVersion      string
	SourceRunID        uint
	StopRequestedAt    *time.Time
	StopRequestedBy    string
	PauseReason        string
	InterruptedReason  string
}

// AgentUpgradeItem records one attempt; VerifiedAt resolves an unconfirmed
// reservation without rewriting the historical timeout outcome.
//
// Ownership: platform.
type AgentUpgradeItem struct {
	ID                uint   `gorm:"primaryKey"`
	RunID             uint   `gorm:"index;uniqueIndex:idx_agent_upgrade_member"`
	NodeUUID          string `gorm:"index;uniqueIndex:idx_agent_upgrade_member;size:128"`
	Name              string
	FromVersion       string
	OS                string
	Arch              string
	Transport         string
	ArtifactName      string
	ArtifactSHA256    string `gorm:"size:64"`
	ArtifactSize      int64
	Phase             string `gorm:"index;size:32"`
	Reason            string
	Error             string
	BaselineSessionID string
	StartedAt         *time.Time
	DeadlineAt        *time.Time
	FinishedAt        *time.Time
	RegisteredAt      *time.Time
	ObservedVersion   string
	VerifiedAt        *time.Time
	VerifiedBy        string
	VerificationCode  string
	VerificationNote  string
}

func createAgentUpgradeTables(db *gorm.DB) error {
	if err := db.AutoMigrate(&AgentUpgradeRun{}); err != nil {
		return err
	}
	return db.AutoMigrate(&AgentUpgradeItem{})
}

func (s *Store) AgentUpgradeRun(id uint) (*AgentUpgradeRun, error) {
	var r AgentUpgradeRun
	err := s.reader().First(&r, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	return &r, err
}

func (s *Store) AgentUpgradeRuns() ([]AgentUpgradeRun, error) {
	var runs []AgentUpgradeRun
	err := s.reader().Order("id desc").Find(&runs).Error
	return runs, err
}

func (s *Store) AgentUpgradeItems(runID uint) ([]AgentUpgradeItem, error) {
	var items []AgentUpgradeItem
	q := s.reader().Order("id")
	if runID != 0 {
		q = q.Where("run_id = ?", runID)
	}
	err := q.Find(&items).Error
	return items, err
}

func (s *Store) AgentUpgradeItem(runID uint, uuid string) (*AgentUpgradeItem, error) {
	var item AgentUpgradeItem
	err := s.reader().Where("run_id = ? AND node_uuid = ?", runID, uuid).First(&item).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	return &item, err
}

// upgradeOutstanding selects the attempts that hold an upgrade slot
// (platform occupancy, ADR 0090 decision 1): those in flight (upgrademodel.SlotPhases),
// and those unconfirmed at heldSince or later and not verified since. An
// unconfirmed attempt holds its slot only for a while (the caller's policy):
// its agent has settled by then, confirmed or rolled back; the attempt itself
// stays unverified until its node says how it ended. The zero heldSince holds
// every unverified one. HoldsSlot is the same rule for an item already read.
func upgradeOutstanding(q *gorm.DB, heldSince time.Time) *gorm.DB {
	return q.Where("phase IN ? OR (phase = ? AND verified_at IS NULL AND finished_at >= ?)", upgrademodel.SlotPhases(), "unconfirmed", heldSince)
}

// InFlight reports whether the attempt is in an in-flight stage.
func (i AgentUpgradeItem) InFlight() bool { return upgrademodel.Item(i).InFlight() }

// HoldsSlot reports whether the attempt holds an upgrade slot at heldSince,
// by upgradeOutstanding's rule.
func (i AgentUpgradeItem) HoldsSlot(heldSince time.Time) bool {
	return upgrademodel.Item(i).HoldsSlot(heldSince)
}

// AgentUpgradeSlotHolders are the attempts that hold a slot
// (upgradeOutstanding), oldest first.
func (s *Store) AgentUpgradeSlotHolders(heldSince time.Time) ([]AgentUpgradeItem, error) {
	var items []AgentUpgradeItem
	err := upgradeOutstanding(s.reader(), heldSince).Order("id").Find(&items).Error
	return items, err
}

// CreateAgentUpgrade atomically creates a batch and its queue. One queue
// exists at a time: another batch's queued nodes refuse it, unless the new
// batch continues that paused or interrupted one, whose old queue it then
// closes. Attempts holding slots do not refuse it: its nodes wait in the
// queue for a slot (ADR 0090 decision 7).
func (s *Store) CreateAgentUpgrade(run *AgentUpgradeRun, items []AgentUpgradeItem, now time.Time) (*AgentUpgradeRun, error) {
	var saved AgentUpgradeRun
	err := s.db.Transaction(func(tx *gorm.DB) error {
		err := tx.Where("idempotency_key = ?", run.IdempotencyKey).First(&saved).Error
		if err == nil {
			if saved.RequestFingerprint != run.RequestFingerprint {
				return ErrAgentUpgradeRequestChanged
			}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if run.SourceRunID != 0 {
			var source AgentUpgradeRun
			if err := tx.First(&source, run.SourceRunID).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return ErrNotFound
				}
				return err
			}
		}
		var queues []AgentUpgradeItem
		if err := tx.Where("phase = ?", "queued").Find(&queues).Error; err != nil {
			return err
		}
		if len(queues) > 0 {
			if run.SourceRunID == 0 {
				return ErrAgentUpgradeConflict
			}
			var source AgentUpgradeRun
			if err := tx.First(&source, run.SourceRunID).Error; err != nil {
				return err
			}
			if source.PauseReason == "" && source.InterruptedReason == "" {
				return ErrAgentUpgradeConflict
			}
			for _, item := range queues {
				if item.RunID != run.SourceRunID {
					return ErrAgentUpgradeConflict
				}
			}
			if err := tx.Model(&AgentUpgradeItem{}).Where("run_id = ? AND phase = ?", source.ID, "queued").Updates(map[string]any{"phase": "cancelled", "reason": "superseded", "finished_at": now}).Error; err != nil {
				return err
			}
			if err := tx.Model(&AgentUpgradeRun{}).Where("id = ? AND stop_requested_at IS NULL", source.ID).Updates(map[string]any{"stop_requested_at": now, "stop_requested_by": run.RequestedBy}).Error; err != nil {
				return err
			}
		}
		if err := tx.Create(run).Error; err != nil {
			return err
		}
		for i := range items {
			items[i].RunID = run.ID
		}
		if len(items) > 0 {
			if err := tx.Create(&items).Error; err != nil {
				return err
			}
		}
		saved = *run
		return nil
	})
	if err == nil {
		s.Bus.PublishChange("agent_upgrade", uintKey(saved.ID), "created")
	}
	return &saved, err
}

// AgentUpgradeSlots is the rule an attempt is claimed under (ADR 0090
// decision 4): fewer than Limit attempts hold a slot (upgradeOutstanding at
// HeldSince); fewer than RunLimit attempts of the claimed one's batch are in
// flight (slotPhases: an unknown outcome does not count); and neither the
// claimed node nor any of Conflicts — the nodes that serve a deployment with
// it — holds a slot.
type AgentUpgradeSlots struct {
	Limit     int
	RunLimit  int
	HeldSince time.Time
	Conflicts []string
}

// ClaimAgentUpgrade starts a queued attempt of a live batch when the slots
// allow it (AgentUpgradeSlots).
func (s *Store) ClaimAgentUpgrade(itemID uint, session string, now, deadline time.Time, slots AgentUpgradeSlots) (bool, error) {
	return s.claimAgentUpgrade(itemID, slots, map[string]any{"phase": "transferring", "baseline_session_id": session, "started_at": now, "deadline_at": deadline})
}

// ClaimAgentUpgradeDrain claims a queued attempt, under the same rule as
// ClaimAgentUpgrade, for the wait that precedes its dispatch: it holds a slot
// in the draining stage, with no session or deadline yet, which the dispatch
// writes when the wait ends.
func (s *Store) ClaimAgentUpgradeDrain(itemID uint, now time.Time, slots AgentUpgradeSlots) (bool, error) {
	return s.claimAgentUpgrade(itemID, slots, map[string]any{"phase": "draining", "started_at": now})
}

// requeueDrain is what returns a draining attempt to the queue: it dispatched
// nothing, so it keeps none of its claim.
func requeueDrain() map[string]any {
	return map[string]any{"phase": "queued", "reason": "", "started_at": nil, "deadline_at": nil, "baseline_session_id": ""}
}

// RequeueAgentUpgradeDrain returns an attempt still in the draining stage to
// the queue, as unstarted as it was before its claim.
func (s *Store) RequeueAgentUpgradeDrain(itemID uint) (bool, error) {
	return s.UpdateAgentUpgradeItem(itemID, []string{"draining"}, requeueDrain())
}

// claimAgentUpgrade is one conditional UPDATE, so the counts, the conflicts
// and the transition are judged together: two claimers — passes of one
// runner, or two servers that each believe they lead — cannot both take the
// last slot, or put two conflicting nodes in slots.
func (s *Store) claimAgentUpgrade(itemID uint, slots AgentUpgradeSlots, values map[string]any) (bool, error) {
	live := s.db.Model(&AgentUpgradeRun{}).Select("id").
		Where("stop_requested_at IS NULL AND COALESCE(pause_reason, '') = '' AND COALESCE(interrupted_reason, '') = ''")
	held := upgradeOutstanding(s.db.Model(&AgentUpgradeItem{}).Select("COUNT(*)"), slots.HeldSince)
	inRun := s.db.Table("agent_upgrade_items AS sibling").Select("COUNT(*)").
		Where("sibling.run_id = agent_upgrade_items.run_id AND sibling.phase IN ?", upgrademodel.SlotPhases())
	self := upgradeOutstanding(s.db.Table("agent_upgrade_items AS holder").Select("1"), slots.HeldSince).
		Where("holder.node_uuid = agent_upgrade_items.node_uuid")
	q := s.db.Model(&AgentUpgradeItem{}).
		Where("id = ? AND phase = ?", itemID, "queued").
		Where("run_id IN (?)", live).
		Where("(?) < ?", held, max(slots.Limit, 1)).
		Where("(?) < ?", inRun, max(slots.RunLimit, 1)).
		Where("NOT EXISTS (?)", self)
	if len(slots.Conflicts) > 0 {
		q = q.Where("NOT EXISTS (?)", upgradeOutstanding(s.db.Model(&AgentUpgradeItem{}).Select("1"), slots.HeldSince).Where("node_uuid IN ?", slots.Conflicts))
	}
	r := q.Updates(values)
	claimed := r.Error == nil && r.RowsAffected == 1
	if claimed {
		s.Bus.PublishChange("agent_upgrade", "", values["phase"].(string))
	}
	return claimed, r.Error
}

// AgentUpgradeRunsWithSuccess is which of the batches have a node confirmed
// on the target: succeeded, or unconfirmed and later verified as
// target_registered. A success is never undone: succeeded is terminal, and a
// verification is written once (VerifyAgentUpgrade). One query over the
// items' run index; nothing is read for no batch.
func (s *Store) AgentUpgradeRunsWithSuccess(runIDs []uint) (map[uint]bool, error) {
	out := map[uint]bool{}
	if len(runIDs) == 0 {
		return out, nil
	}
	var ids []uint
	err := s.reader().Model(&AgentUpgradeItem{}).Distinct("run_id").
		Where("run_id IN ? AND (phase = ? OR (phase = ? AND verification_code = ?))", runIDs, "succeeded", "unconfirmed", "target_registered").
		Pluck("run_id", &ids).Error
	for _, id := range ids {
		out[id] = true
	}
	return out, err
}

// UpdateAgentUpgradeItem is a compare-and-set transition, so late workers
// cannot reopen finished history or overwrite another attempt.
func (s *Store) UpdateAgentUpgradeItem(id uint, from []string, values map[string]any) (bool, error) {
	r := s.db.Model(&AgentUpgradeItem{}).Where("id = ? AND phase IN ?", id, from).Updates(values)
	if r.Error == nil && r.RowsAffected > 0 {
		s.Bus.PublishChange("agent_upgrade", "", "updated")
	}
	return r.RowsAffected > 0, r.Error
}

func (s *Store) PauseAgentUpgrade(id uint, reason string) error {
	err := s.db.Model(&AgentUpgradeRun{}).Where("id = ?", id).Update("pause_reason", reason).Error
	if err == nil {
		s.Bus.PublishChange("agent_upgrade", uintKey(id), "paused")
	}
	return err
}

func (s *Store) StopAgentUpgrade(id uint, now time.Time, actor string) error {
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var run AgentUpgradeRun
		if err := tx.First(&run, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if err := tx.Model(&AgentUpgradeRun{}).Where("id = ? AND stop_requested_at IS NULL", run.ID).Updates(map[string]any{"stop_requested_at": now, "stop_requested_by": actor}).Error; err != nil {
			return err
		}
		// A draining attempt has dispatched nothing yet: it is cancelled with
		// the queue, so no later step can return it there under a stopped
		// batch, and its dispatch, which moves it out of the stage by
		// compare-and-set, cannot happen.
		return tx.Model(&AgentUpgradeItem{}).Where("run_id = ? AND phase IN ?", id, []string{"queued", "draining"}).Updates(map[string]any{"phase": "cancelled", "reason": "stopped", "finished_at": now, "started_at": nil}).Error
	})
	if err == nil {
		s.Bus.PublishChange("agent_upgrade", uintKey(id), "stopped")
	}
	return err
}

func (s *Store) VerifyAgentUpgrade(id uint, at time.Time, by, code, note string) (bool, error) {
	r := s.db.Model(&AgentUpgradeItem{}).Where("id = ? AND phase = ? AND verified_at IS NULL", id, "unconfirmed").Updates(map[string]any{"verified_at": at, "verified_by": by, "verification_code": code, "verification_note": note})
	if r.Error == nil && r.RowsAffected > 0 {
		s.Bus.PublishChange("agent_upgrade", "", "verified")
	}
	return r.RowsAffected > 0, r.Error
}

// RecoverAgentUpgrades never repeats I/O that may already have installed a
// binary. The runner observes these rows against their persisted deadline.
func (s *Store) RecoverAgentUpgrades(target string) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&AgentUpgradeItem{}).Where("phase IN ?", []string{"transferring", "waiting_registration"}).Update("phase", "observing_recovery").Error; err != nil {
			return err
		}
		// A draining attempt dispatched nothing: the node was only taken out
		// of the gateway's routing, in memory, and that ended with the
		// process. It goes back to the queue for the next dispatch.
		if err := tx.Model(&AgentUpgradeItem{}).Where("phase = ?", "draining").Updates(requeueDrain()).Error; err != nil {
			return err
		}
		// Older servers paused a batch whenever one node's attempt went
		// unconfirmed, and left it for an administrator. An unconfirmed
		// attempt no longer pauses anything, so those batches go on.
		if err := tx.Model(&AgentUpgradeRun{}).Where("pause_reason = ?", "confirmation_required").Update("pause_reason", "").Error; err != nil {
			return err
		}
		unfinished := tx.Model(&AgentUpgradeItem{}).Select("run_id").Where("phase IN ? OR (phase = ? AND verified_at IS NULL)", []string{"queued", "observing_recovery"}, "unconfirmed")
		return tx.Model(&AgentUpgradeRun{}).Where("target_version <> ? AND id IN (?)", target, unfinished).Update("interrupted_reason", "target_changed").Error
	})
}

func (s *Store) AgentUpgradePendingItems() ([]AgentUpgradeItem, error) {
	var items []AgentUpgradeItem
	err := s.reader().Where("phase IN ? OR (phase = ? AND verified_at IS NULL)", []string{"queued", "draining", "transferring", "waiting_registration", "observing_recovery"}, "unconfirmed").Order("id").Find(&items).Error
	return items, err
}
func (s *Store) AgentUpgradeQueuedBlocker() (*AgentUpgradeItem, error) {
	var item AgentUpgradeItem
	err := s.reader().Where("phase = ?", "queued").Order("id").First(&item).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &item, err
}

func (s *Store) InterruptAgentUpgrade(id uint, reason string) error {
	err := s.db.Model(&AgentUpgradeRun{}).Where("id = ?", id).Update("interrupted_reason", reason).Error
	if err == nil {
		s.Bus.PublishChange("agent_upgrade", uintKey(id), "interrupted")
	}
	return err
}
