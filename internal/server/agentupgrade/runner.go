package agentupgrade

import (
	"context"
	"sort"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Observe is called from the Hub's control reader. It never waits on SQLite
// or a worker. Polling live formal sessions recovers missed success signals.
func (s *Service) Observe(o Observation) {
	select {
	case s.events <- o:
		s.notify()
	default:
		s.cfg.Logger.Warn("agent upgrade observation queue full", "node", o.NodeUUID)
	}
}

// Run is the dispatch loop. It runs only while this member is the scheduling
// leader (RunBeside): it recovers once as it starts, then passes until ctx
// ends, and leaves nothing of its own in memory when it returns.
func (s *Service) Run(ctx context.Context) {
	if !s.running.CompareAndSwap(false, true) {
		return
	}
	defer s.running.Store(false)
	started := s.now()
	s.termStarted.Store(&started)
	defer s.endLeadership()
	// Before the leadership's memory goes: every attempt's goroutine ends,
	// with its last compare-and-set write (ADR 0090 decision 10).
	defer s.attempts.stopAll()
	if !s.beginLeadershipUntil(ctx) {
		return
	}
	ticker := time.NewTicker(s.cfg.PollInterval)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		// A pass cut short by the context's end is this Run ending, not a
		// failure.
		if err := s.reconcile(ctx); err != nil && ctx.Err() == nil {
			s.cfg.Logger.Error("agent upgrade reconcile failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.wake:
		}
	}
}

func (s *Service) reconcile(ctx context.Context) error {
	if err := s.retainHistory(); err != nil {
		return err
	}
	items, err := s.st.AgentUpgradePendingItems()
	if err != nil {
		return err
	}
	// End the gateway preferences of attempts that are no longer active, and
	// return an attempt found in the draining stage with no drain held here
	// to the queue — it dispatched nothing, and leaving it there would hold
	// its slot until the next leader's recovery.
	active, pending := make(map[uint]bool, len(items)), make(map[uint]bool, len(items))
	for _, i := range items {
		pending[i.ID] = true
		if activePhase(i.Phase) {
			active[i.ID] = true
		}
	}
	s.holds.releaseInactive(active)
	s.holds.forgetRequeues(pending)
	// A pass that found an attempt settled, or cancelled by a stop, ends its
	// goroutine.
	s.attempts.cancelInactive(active)
	if err := s.requeueAbandonedDrains(items); err != nil {
		return err
	}
	// Record expiry before consuming fresh evidence. A late formal reconnect
	// can verify the reservation, but cannot rewrite a missed deadline as success.
	for index := range items {
		i := &items[index]
		// A draining attempt has no deadline until it is dispatched: its wait
		// is bounded by DrainTimeout, on the goroutine carrying it.
		if i.Phase != "draining" && activePhase(i.Phase) && (i.DeadlineAt == nil || !s.now().Before(*i.DeadlineAt)) {
			if err := s.unconfirmed(*i, "confirmation_timeout", "the agent upgrade was not confirmed before its deadline"); err != nil {
				return err
			}
			i.Phase = "unconfirmed"
		}
	}
	if err := s.settleRemovedNodes(items); err != nil {
		return err
	}
	s.forgetSettled(items)
	for _, i := range items {
		if activePhase(i.Phase) || (i.Phase == "unconfirmed" && i.VerifiedAt == nil) {
			if err := s.observeConnection(i); err != nil {
				return err
			}
		}
	}
	for {
		select {
		case o := <-s.events:
			if err := s.observeEvent(o); err != nil {
				return err
			}
		default:
			goto drained
		}
	}
drained:
	items, err = s.st.AgentUpgradePendingItems()
	if err != nil {
		return err
	}
	// After the events: a rolled-back agent's own report settles its attempt
	// first, with its words.
	for _, i := range items {
		if err := s.backOnOldVersion(i); err != nil {
			return err
		}
	}
	return s.dispatch(ctx, items)
}

func (s *Service) artifactFailure(i store.AgentUpgradeItem, err error) error {
	if saveErr := s.finish(i, "failed", "artifact_unavailable", err.Error()); saveErr != nil {
		return saveErr
	}
	return s.st.PauseAgentUpgrade(i.RunID, "artifact_unavailable")
}
func (s *Service) finish(i store.AgentUpgradeItem, phase, reason, detail string) error {
	now := s.now()
	s.attempts.cancel(i.ID)
	s.holds.release(i.ID)
	changed, err := s.st.UpdateAgentUpgradeItem(i.ID, []string{"transferring", "waiting_registration", "observing_recovery"}, map[string]any{"phase": phase, "reason": reason, "error": detail, "finished_at": now})
	if err == nil && changed && phase == "failed" && strings.TrimSpace(detail) != "" {
		s.setUpgradeError(i.NodeUUID, detail)
	}
	s.notify()
	return err
}

// unconfirmed records an attempt that missed its deadline. Its batch goes on:
// how this one node ended concerns only that node, and the platform settles
// it by itself when the node is seen again (observeConnection,
// backOnOldVersion, observeEvent) or is removed (settleRemovedNodes). The
// attempt holds its own slot and node for UnconfirmedHold (heldSince); it no
// longer counts toward its batch's own limit, so a batch still on its first
// node goes on with the next one at once (ADR 0090 decision 9). Nothing waits
// for an administrator.
func (s *Service) unconfirmed(i store.AgentUpgradeItem, reason, detail string) error {
	if err := s.finish(i, "unconfirmed", reason, detail); err != nil {
		return err
	}
	return s.pauseOnRepeatedUnknownOutcome(i.RunID)
}

// PauseRepeatedUnknownOutcome pauses a batch whose two most recently settled
// nodes both ended with an unknown outcome.
const PauseRepeatedUnknownOutcome = "repeated_unknown_outcome"

// pauseOnRepeatedUnknownOutcome is the batch's circuit breaker. One node that
// goes silent is that node's matter and the batch goes on; the batch's two
// most recently settled nodes both silent say something about the target
// build or the network, and going on would take the fleet's agents away with
// nobody watching. Nodes still in flight do not count. The batch then
// pauses, saying why, and an administrator continues it. An attempt later
// seen on the target version did succeed and does not count.
func (s *Service) pauseOnRepeatedUnknownOutcome(runID uint) error {
	items, err := s.st.AgentUpgradeItems(runID)
	if err != nil {
		return err
	}
	// Settled: started and no longer in flight, in the order they settled
	// (ADR 0090 decision 9). With one slot that is the order they started.
	attempted := make([]store.AgentUpgradeItem, 0, len(items))
	for _, i := range items {
		if i.StartedAt != nil && i.FinishedAt != nil && !activePhase(i.Phase) {
			attempted = append(attempted, i)
		}
	}
	sort.SliceStable(attempted, func(a, b int) bool { return attempted[a].FinishedAt.Before(*attempted[b].FinishedAt) })
	if len(attempted) < 2 {
		return nil
	}
	for _, i := range attempted[len(attempted)-2:] {
		if i.Phase != "unconfirmed" || i.VerificationCode == "target_registered" {
			return nil
		}
	}
	return s.st.PauseAgentUpgrade(runID, PauseRepeatedUnknownOutcome)
}

func (s *Service) observeConnection(i store.AgentUpgradeItem) error {
	conn, ok := s.cfg.Transport.AgentUpgradeConnection(i.NodeUUID)
	if !ok || !conn.Ready || conn.SessionID == "" || conn.SessionID == i.BaselineSessionID {
		return nil
	}
	run, err := s.st.AgentUpgradeRun(i.RunID)
	if err != nil {
		return err
	}
	if conn.Version != run.TargetVersion {
		return nil
	}
	now := s.now()
	if i.Phase == "unconfirmed" {
		changed, err := s.st.VerifyAgentUpgrade(i.ID, now, "system", "target_registered", "the original upgrade later reached the fixed target on a new formal session")
		if err == nil && changed {
			s.setUpgradeError(i.NodeUUID, "")
		}
		return err
	}
	s.attempts.cancel(i.ID)
	s.holds.release(i.ID)
	changed, err := s.st.UpdateAgentUpgradeItem(i.ID, []string{"transferring", "waiting_registration", "observing_recovery"}, map[string]any{"phase": "succeeded", "reason": "target_registered", "registered_at": now, "observed_version": conn.Version, "finished_at": now})
	if err == nil && changed {
		s.setUpgradeError(i.NodeUUID, "")
	}
	s.notify()
	return err
}

func (s *Service) observeEvent(o Observation) error {
	if o.State == "registered" {
		if strings.TrimSpace(o.Version) == s.cfg.TargetVersion && s.cfg.TargetVersion != "" {
			if conn, online := s.cfg.Transport.AgentUpgradeConnection(o.NodeUUID); online && conn.SessionID == o.SessionID && conn.Version == s.cfg.TargetVersion {
				s.setUpgradeError(o.NodeUUID, "")
			}
		}
		return nil
	}
	if o.State != "failed" {
		return nil
	}
	items, err := s.st.AgentUpgradePendingItems()
	if err != nil {
		return err
	}
	// A node can have an attempt in flight and an older one still
	// unconfirmed (once the older stops holding the slot, the node may be
	// upgraded again): a failure is the attempt in flight's first.
	sort.SliceStable(items, func(a, b int) bool { return activePhase(items[a].Phase) && !activePhase(items[b].Phase) })
	for _, i := range items {
		if i.NodeUUID != o.NodeUUID || (!activePhase(i.Phase) && !(i.Phase == "unconfirmed" && i.VerifiedAt == nil)) || i.StartedAt == nil {
			continue
		}
		if !o.At.IsZero() && o.At.Before(*i.StartedAt) {
			continue
		}
		conn, online := s.cfg.Transport.AgentUpgradeConnection(i.NodeUUID)
		if o.SessionID == "" || !online || conn.SessionID != o.SessionID {
			continue
		}
		if o.SessionID != i.BaselineSessionID && o.Code != proto.ErrorAgentUpgradeRolledBack {
			continue
		}
		if o.Code == proto.ErrorAgentUpgradeInProgress {
			return nil
		}
		run, err := s.st.AgentUpgradeRun(i.RunID)
		if err != nil {
			return err
		}
		if conn.Version == run.TargetVersion {
			continue
		}
		// A rollback has its own reason, which the upgrade view already
		// explains; any other agent failure is agent_failed with its detail.
		reason := "agent_failed"
		if o.Code == proto.ErrorAgentUpgradeRolledBack {
			reason = "rolled_back"
		}
		if i.Phase == "unconfirmed" {
			changed, err := s.st.VerifyAgentUpgrade(i.ID, s.now(), "system", reason, o.Error)
			if err == nil && changed && strings.TrimSpace(o.Error) != "" {
				s.setUpgradeError(i.NodeUUID, o.Error)
			}
			return err
		}
		return s.finish(i, "failed", reason, o.Error)
	}
	return nil
}

// settleRemovedNodes settles the unconfirmed attempts whose node the
// platform no longer has (deleted by hand, or by a sweep once the cloud or
// the cluster dropped it): that node's agent will never come back to confirm
// or fail them, so nothing else would end the hold on the slot. Only an
// attempt past its deadline is settled, never one in flight: deleting a
// Kubernetes or Slurm node, or forcing a deletion, leaves its agent running,
// and it enrolls again under a new identity while the upgrade it was given
// may still be applying; the deadline bounds that, as it does for any
// attempt. The sweeps remove a node only after it has been gone longer than
// the deadline, so their attempts are always unconfirmed by then.
func (s *Service) settleRemovedNodes(items []store.AgentUpgradeItem) error {
	seen := make(map[string]struct{})
	var uuids []string
	addUUID := func(uuid string) {
		if _, ok := seen[uuid]; !ok {
			seen[uuid] = struct{}{}
			uuids = append(uuids, uuid)
		}
	}
	for _, i := range items {
		if i.Phase == "unconfirmed" && i.VerifiedAt == nil {
			addUUID(i.NodeUUID)
		}
	}
	errUUIDs := s.upgradeErrorUUIDs()
	for _, uuid := range errUUIDs {
		addUUID(uuid)
	}
	if len(uuids) == 0 {
		return nil
	}
	exists, err := s.st.ExistingNodeUUIDs(uuids)
	if err != nil {
		return err
	}
	for _, uuid := range errUUIDs {
		if !exists[uuid] {
			s.setUpgradeError(uuid, "")
		}
	}
	for index := range items {
		i := &items[index]
		if exists[i.NodeUUID] {
			continue
		}
		if i.Phase == "unconfirmed" && i.VerifiedAt == nil {
			if _, err := s.st.VerifyAgentUpgrade(i.ID, s.now(), "system", ReasonNodeRemoved, ""); err != nil {
				return err
			}
			s.setUpgradeError(i.NodeUUID, "")
			now := s.now()
			i.VerifiedAt = &now
			s.notify()
			s.cfg.Logger.Info("agent upgrade attempt settled: its node was removed", "run", i.RunID, "node", i.NodeUUID)
		}
	}
	return nil
}

// ReasonNodeRemoved is the verification code of an unconfirmed attempt whose
// node was removed from the platform.
const ReasonNodeRemoved = "node_removed"

// heldSince is the time from which an unconfirmed attempt still holds its
// slot (store.upgradeOutstanding): one that missed its deadline longer than
// UnconfirmedHold ago no longer does. By the deadline the agent has settled
// the upgrade itself: a new binary that does not register within its own
// confirmation window puts the previous one back, and one that was off then
// does so as it starts. What is left is not knowing how it ended, which only
// concerns that node, and that node is upgraded only once it is online again,
// on a confirmed binary. UnconfirmedHold covers clock skew between node and
// server and the legacy download path.
func (s *Service) heldSince() time.Time { return s.now().Add(-s.cfg.UnconfirmedHold) }

// oldVersionSession is a node seen back on a new session at a version other
// than the target, and when.
type oldVersionSession struct {
	session string
	at      time.Time
}

// backOnOldVersion settles an unconfirmed attempt whose node is back on a
// new session at a version other than the target: the upgrade did not take
// effect (it never arrived, or the agent rolled it back). A rolled-back agent
// reports that just after it registers, which settles the attempt with the
// agent's own words (observeEvent), so the node is watched for
// OldVersionSettle before it is settled here, as reconnected_old_version. An
// attempt still in flight is left to its deadline.
func (s *Service) backOnOldVersion(i store.AgentUpgradeItem) error {
	if i.Phase != "unconfirmed" || i.VerifiedAt != nil {
		return nil
	}
	conn, ok := s.cfg.Transport.AgentUpgradeConnection(i.NodeUUID)
	if !ok || !conn.Ready || conn.SessionID == "" {
		return nil
	}
	run, err := s.st.AgentUpgradeRun(i.RunID)
	if err != nil {
		return err
	}
	if conn.Version == run.TargetVersion {
		return nil // observeConnection settles it as target_registered
	}
	if conn.SessionID == i.BaselineSessionID {
		// The agent never restarted: it is the process that was asked to
		// upgrade, still on its old version. Once the attempt no longer
		// holds the slot the agent has given the upgrade up (heldSince), so
		// it did not take effect; without this the attempt would stay open
		// for as long as the node stays connected.
		if i.FinishedAt == nil || !i.FinishedAt.Before(s.heldSince()) {
			return nil
		}
		verified, err := s.st.VerifyAgentUpgrade(i.ID, s.now(), "system", ReasonStillOnOldVersion, "")
		if err != nil || !verified {
			return err
		}
		s.notify()
		s.cfg.Logger.Info("agent upgrade attempt settled: its node never left its old version", "run", i.RunID, "node", i.NodeUUID, "version", conn.Version)
		return nil
	}
	if s.oldVersion == nil {
		s.oldVersion = map[uint]oldVersionSession{}
	}
	seen, ok := s.oldVersion[i.ID]
	if !ok || seen.session != conn.SessionID {
		s.oldVersion[i.ID] = oldVersionSession{session: conn.SessionID, at: s.now()}
		return nil
	}
	if s.now().Sub(seen.at) < s.cfg.OldVersionSettle {
		return nil
	}
	delete(s.oldVersion, i.ID)
	verified, err := s.st.VerifyAgentUpgrade(i.ID, s.now(), "system", ReasonReconnectedOldVersion, "")
	if err != nil || !verified {
		return err
	}
	s.notify()
	s.cfg.Logger.Info("agent upgrade attempt settled: its node is back on its old version", "run", i.RunID, "node", i.NodeUUID, "version", conn.Version)
	return nil
}

// forgetSettled drops what backOnOldVersion watched of attempts no longer
// unconfirmed and unverified (settled since, by any path).
func (s *Service) forgetSettled(items []store.AgentUpgradeItem) {
	open := map[uint]bool{}
	for _, i := range items {
		if i.Phase == "unconfirmed" && i.VerifiedAt == nil {
			open[i.ID] = true
		}
	}
	for id := range s.oldVersion {
		if !open[id] {
			delete(s.oldVersion, id)
		}
	}
}

// ReasonReconnectedOldVersion is the verification code of an unconfirmed
// attempt whose node came back on a version other than the target.
const ReasonReconnectedOldVersion = "reconnected_old_version"

// ReasonStillOnOldVersion is the verification code of an unconfirmed attempt
// whose node stayed connected, on the session and version it had, past the
// hold: the upgrade never took effect.
const ReasonStillOnOldVersion = "still_old_version"
