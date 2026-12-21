package agentupgrade

import (
	"context"
	"sync"
	"time"
)

// RunBeside runs Run beside other under one context and returns once both
// have. The app gives it, as one loop, to the leader supervision the
// controller runs under (ADR 0090 decision 10): the two share one leader
// observation, and losing leadership ends both. Either loop ending on its
// own ends the other too, so the supervisor sees the pair exit and starts
// it again rather than leaving one loop running alone. A single server,
// which has no such supervision, runs it directly.
func (s *Service) RunBeside(ctx context.Context, other func(context.Context)) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer cancel()
		s.Run(ctx)
	}()
	other(ctx)
	cancel()
	wg.Wait()
}

// beginLeadership is what Run does once as it starts, before its first pass:
// it settles what the previous leader, or a server that stopped, left in
// flight (store.RecoverAgentUpgrades), and interrupts the batches whose
// fixed artifacts changed (recoverArtifacts). It is not in New: a member that
// assembles its business generation, a follower beside a leader that is
// mid-batch, must not rewrite the leader's upgrades.
func (s *Service) beginLeadership(context.Context) error {
	if err := s.st.RecoverAgentUpgrades(s.cfg.TargetVersion); err != nil {
		return err
	}
	return s.recoverArtifacts()
}

// endLeadership drops what this Run kept in memory: the gateway preferences
// its drains took, the requeue counts, the read of where deployments sit and
// the watch of nodes back on their old version. It runs after every attempt's
// goroutine has ended, so nothing else touches oldVersion then. The next Run, here or on another
// member, starts from the persisted stages alone.
func (s *Service) endLeadership() {
	s.termStarted.Store(nil)
	s.holds.releaseAll()
	s.holds.forgetRequeues(nil)
	s.sharing.discard()
	s.oldVersion = nil
	s.errMu.Lock()
	clear(s.latestErrors)
	s.errMu.Unlock()
}

// beginLeadershipUntil retries beginLeadership until it succeeds or ctx
// ends: Run dispatches nothing before the recovery has run.
func (s *Service) beginLeadershipUntil(ctx context.Context) bool {
	for {
		err := s.beginLeadership(ctx)
		if err == nil {
			return true
		}
		s.cfg.Logger.Error("agent upgrade recovery failed", "err", err)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(s.cfg.PollInterval):
		}
	}
}
