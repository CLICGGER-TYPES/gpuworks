package agentupgrade

import (
	"context"
	"errors"
	"slices"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// dispatch hands the free slots to the queue of the running batches, in its
// order (ADR 0090 decisions 1–3, 9). A node held back — by its own earlier
// upgrade, its batch's first node, a conflicting slot holder, or full slots —
// is passed over for the next one, so a conflict does not idle the slots.
// Each node it starts is claimed in the store under the same rule
// (store.AgentUpgradeSlots). With every slot held it reads nothing more.
func (s *Service) dispatch(ctx context.Context, items []store.AgentUpgradeItem) error {
	holders := s.holders(items)
	if len(holders) >= s.cfg.Slots {
		return nil
	}
	queued := false
	for _, i := range items {
		queued = queued || i.Phase == "queued"
	}
	if !queued {
		return nil
	}
	runs, err := s.st.AgentUpgradeRuns()
	if err != nil {
		return err
	}
	queue := dispatchable(items, runs)
	if len(queue) == 0 {
		return nil
	}
	nodes := make([]string, 0, len(holders)+len(queue))
	for _, i := range holders {
		nodes = append(nodes, i.NodeUUID)
	}
	for _, i := range queue {
		nodes = append(nodes, i.NodeUUID)
	}
	share, err := s.sharingOf(nodes)
	if err != nil {
		return err
	}
	sc, err := s.newScheduler(holders, queue, share)
	if err != nil {
		return err
	}
	byID := make(map[uint]store.AgentUpgradeRun, len(runs))
	for _, r := range runs {
		byID[r.ID] = r
	}
	for _, i := range queue {
		// A pass whose context ended claims nothing more: the slots are the
		// next leader's, and an upgrade sent on this context could only fail
		// into server_stopped (ADR 0090 decision 10).
		if err := ctx.Err(); err != nil {
			return err
		}
		if sc.full() {
			return nil
		}
		if sc.wait(i) != nil {
			continue
		}
		slots := s.claim(sc, i)
		sc.take(i, s.now())
		started, err := s.start(ctx, byID[i.RunID], i, slots)
		if err != nil {
			return err
		}
		if !started {
			sc.untake(i)
		}
	}
	return nil
}

// start judges a queued node as it is now and claims it, reporting whether
// it took a slot. A node no longer eligible is skipped, with why, as serially
// (ADR 0090 decision 9): it takes no slot. What its drain waits for is read
// before the claim, so a failed read leaves it queued.
func (s *Service) start(ctx context.Context, run store.AgentUpgradeRun, item store.AgentUpgradeItem, slots store.AgentUpgradeSlots) (bool, error) {
	conn, online := s.cfg.Transport.AgentUpgradeConnection(item.NodeUUID)
	now := s.now()
	skip := func(reason, detail string) (bool, error) {
		_, err := s.st.UpdateAgentUpgradeItem(item.ID, []string{"queued"}, map[string]any{"phase": "skipped", "reason": reason, "error": detail, "finished_at": now})
		s.notify()
		return false, err
	}
	if !online || conn.SessionID == "" {
		return skip("offline", "node went offline before dispatch")
	}
	if conn.Version == run.TargetVersion {
		return skip("already_current", "the agent already matches the target")
	}
	if item.Transport == "push" && !slices.Contains(conn.Caps, proto.CapUpgradePush) {
		return skip("capabilities_changed", "agent capabilities changed; preview again")
	}
	node, err := s.st.NodeByUUID(item.NodeUUID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return skip("node_deleted", "node was deleted before dispatch")
		}
		return false, err
	}
	if proto.AgentBinaryName(node.OS, node.Arch) != item.ArtifactName {
		return skip("platform_changed", "the agent platform changed; preview again")
	}
	if node.KubeClusterID != 0 && !slices.Contains(conn.Caps, proto.CapKubeBinaryUpgrade) {
		return skip("kubernetes", "the agent could not start from the node's state directory and runs its image's own binary, which an upgrade cannot replace")
	}
	if item.Transport == "pull" && node.ConnectMode == "server_dial" {
		return skip("legacy_unverified", "this older server-dial agent cannot prove a download address")
	}
	// The upgrade restarts the agent under whatever serves on the node: when
	// its deployments are served elsewhere, let those requests finish first,
	// routed there meanwhile (drain.go).
	set, err := s.planDrain(node)
	if err != nil {
		return false, err
	}
	// At most one goroutine per upgrade: one left from an earlier claim of
	// it (its drain requeued it) ends before this claim.
	s.attempts.cancelAndWait(item.ID)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if s.holds.requeues(item.ID) >= maxDrainRequeues {
		// The node reconnected under every drain so far: waiting again would
		// hold its slot without ever upgrading it, so this dispatch does not
		// wait.
		set = nil
	}
	if len(set) > 0 {
		claimed, err := s.st.ClaimAgentUpgradeDrain(item.ID, now, slots)
		if err != nil || !claimed {
			return false, err
		}
		item.Phase, item.StartedAt = "draining", &now
		s.holds.take(item.ID, s.cfg.Gateway, set)
		s.notify()
	} else {
		deadline := now.Add(s.cfg.TransferTimeout + s.cfg.ConfirmTimeout)
		claimed, err := s.st.ClaimAgentUpgrade(item.ID, conn.SessionID, now, deadline, slots)
		if err != nil || !claimed {
			return false, err
		}
		item.BaselineSessionID, item.StartedAt, item.DeadlineAt, item.Phase = conn.SessionID, &now, &deadline, "transferring"
	}
	s.setUpgradeError(item.NodeUUID, "")
	s.attempts.start(ctx, item.ID, func(ctx context.Context) error {
		return s.carry(ctx, run, item, conn, set)
	}, func(err error) {
		s.cfg.Logger.Error("agent upgrade dispatch failed", "node", item.NodeUUID, "err", err)
	})
	return true, nil
}

// carry takes a claimed attempt through its drain, when it has one, and its
// transfer, on the attempt's own goroutine (attempts). Its writes are
// compare-and-set on the stage, so whichever side settles the attempt first
// wins; when its own write fails it drops the drain preference and returns.
func (s *Service) carry(ctx context.Context, run store.AgentUpgradeRun, item store.AgentUpgradeItem, conn Connection, set drainSet) error {
	if len(set) > 0 {
		ok, err := s.drain(ctx, &item, set)
		if err != nil || !ok {
			return err
		}
		// A context that ended while it drained dispatches nothing: the
		// attempt stays draining, without its preference, for the next
		// leader's recovery to requeue.
		if ctx.Err() != nil {
			s.holds.release(item.ID)
			return ctx.Err()
		}
		// A node that reconnected, or went, while it drained is judged again
		// from the queue, with the checks of start, on its new session.
		baseline := conn.SessionID
		var online bool
		if conn, online = s.cfg.Transport.AgentUpgradeConnection(item.NodeUUID); !online || conn.SessionID != baseline {
			return s.requeueDrain(item)
		}
		now := s.now()
		if ok, err := s.dispatchDrained(&item, conn.SessionID, now, now.Add(s.cfg.TransferTimeout+s.cfg.ConfirmTimeout)); err != nil || !ok {
			return err
		}
	}
	return s.transfer(ctx, run, item, conn)
}

// transfer sends the dispatched attempt its fixed artifact, or asks its agent
// to fetch it, and records what is known of the outcome.
func (s *Service) transfer(ctx context.Context, run store.AgentUpgradeRun, item store.AgentUpgradeItem, conn Connection) error {
	// A context that ended after the claim and before anything was sent
	// returns the attempt to the queue, unclaimed: it was sent nothing, so
	// it is no unknown outcome (ADR 0090 decision 10).
	if ctx.Err() != nil {
		s.holds.release(item.ID)
		_, err := s.st.UpdateAgentUpgradeItem(item.ID, []string{"transferring"}, map[string]any{"phase": "queued", "reason": "", "started_at": nil, "deadline_at": nil, "baseline_session_id": ""})
		s.notify()
		return errors.Join(ctx.Err(), err)
	}
	m, err := s.loadManifest(run.ID)
	if err != nil {
		return s.artifactFailure(item, err)
	}
	a, ok := m[item.ArtifactName]
	if !ok {
		return s.artifactFailure(item, errors.New("the fixed artifact is missing from the manifest"))
	}
	binary, err := s.readArtifact(a)
	if err != nil {
		return s.artifactFailure(item, err)
	}
	transferCtx, cancel := context.WithTimeout(ctx, s.cfg.TransferTimeout)
	defer cancel()
	if item.Transport == "push" {
		err = s.cfg.Transport.PushAgentUpgrade(transferCtx, item.NodeUUID, conn.SessionID, a.Name, binary)
	} else {
		err = s.cfg.Transport.RequestAgentUpgrade(transferCtx, item.NodeUUID, conn.SessionID)
	}
	if ctx.Err() != nil {
		s.holds.release(item.ID)
		_, saveErr := s.st.UpdateAgentUpgradeItem(item.ID, []string{"transferring"}, map[string]any{"phase": "observing_recovery", "reason": "server_stopped", "error": "server stopped while the upgrade outcome was pending"})
		return saveErr
	}
	if err != nil {
		var rejected *RejectedError
		if errors.As(err, &rejected) && !rejected.Busy {
			return s.finish(item, "failed", "agent_rejected", err.Error())
		}
		// The transfer failed: the agent most likely did not restart, and the
		// node's instances serve on, so they are preferred again at once
		// rather than for as long as the outcome stays open.
		s.holds.release(item.ID)
		_, saveErr := s.st.UpdateAgentUpgradeItem(item.ID, []string{"transferring"}, map[string]any{"phase": "observing_recovery", "reason": "transport_uncertain", "error": err.Error()})
		s.notify()
		return saveErr
	}
	if item.Transport == "push" {
		confirmDeadline := s.now().Add(s.cfg.ConfirmTimeout)
		changed, err := s.st.UpdateAgentUpgradeItem(item.ID, []string{"transferring"}, map[string]any{"phase": "waiting_registration", "deadline_at": confirmDeadline})
		if err == nil && !changed {
			// Settled meanwhile (seen on the target, or failed): the
			// preference ends with this goroutine.
			s.holds.release(item.ID)
		}
		s.notify()
		return err
	}
	s.notify()
	return nil
}
