package hub

import (
	"context"
	"time"
)

// watchAgentLiveness pings the agent-facing yamux session of a dedicated
// lane=ctrl relay on livenessPingInterval and closes the relay if a ping goes
// unanswered for livenessPingTimeout.
//
// When a VIP drifts off this member (GWKS-980), an agent co-located on this
// host has its local TCP socket to the former VIP silently blackholed while
// this member's member-route connection to the leader remains healthy. Without
// an agent-facing check, the relay keeps answering the leader's watchRelay
// pings for 30-40 s until yamux keepalive expires, keeping the dead session
// live on the leader. Dedicated ctrl lanes carry no bulk data, so an
// unanswered ping bounds teardown to livenessPingInterval + livenessPingTimeout.
func (a *relayedAgent) watchAgentLiveness(ctx context.Context) {
	for {
		interval := time.Duration(livenessPingInterval.Load())
		wait := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			wait.Stop()
			return
		case <-a.done:
			wait.Stop()
			return
		case <-a.agent.CloseChan():
			wait.Stop()
			return
		case <-wait.C:
		}
		answered := make(chan error, 1)
		go func() {
			_, err := a.agent.Ping()
			answered <- err
		}()
		timeout := time.Duration(livenessPingTimeout.Load())
		deadline := time.NewTimer(timeout)
		select {
		case <-ctx.Done():
			deadline.Stop()
			return
		case <-a.done:
			deadline.Stop()
			return
		case <-a.agent.CloseChan():
			deadline.Stop()
			return
		case err := <-answered:
			deadline.Stop()
			if err != nil {
				if !a.agent.IsClosed() {
					if a.relay.log != nil {
						a.relay.log.Warn("relayed agent control connection stopped answering; closing relay",
							"remote", a.remote, "session_id", a.sessionID, "unanswered_for", timeout, "err", err)
					}
					a.close()
				}
				return
			}
		case <-deadline.C:
			if ctx.Err() != nil || a.gone() || a.agent.IsClosed() {
				return
			}
			if a.relay.log != nil {
				a.relay.log.Warn("relayed agent control connection stopped answering; closing relay",
					"remote", a.remote, "session_id", a.sessionID, "unanswered_for", timeout)
			}
			a.close()
			return
		}
	}
}
