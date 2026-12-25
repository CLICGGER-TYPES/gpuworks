//go:build linux && dqlite

package cluster

import (
	"context"
	"time"

	"github.com/canonical/go-dqlite/v3/client"
)

// nodeLeaderQueryInterval is how often this member asks its own database
// node which leader it knows, and how long one question may take
// (ADR 0109 decision 14). The node answers from its memory; a node that does
// not answer in time says nothing about having no leader.
const nodeLeaderQueryInterval = 500 * time.Millisecond

// nodeLeaderQueryWakeCoalesce prevents a burst of role events during a handover
// from triggering back-to-back local queries tighter than this interval.
const nodeLeaderQueryWakeCoalesce = 25 * time.Millisecond

func (l *nodeLeadership) queryWake() <-chan struct{} {
	if l == nil {
		return nil
	}
	return l.queryWakeCh
}

// queryNodeLeader asks the node at self which leader it knows and what role
// its configuration gives self, every nodeLeaderQueryInterval (or promptly when
// leadership.requestLeaderQuery wakes it after a transfer/step-down) until ctx
// ends, on one connection of its own that is opened again after a failure.
// It stands in for role records the database process dropped; it never
// opens a connection of the business pools.
func queryNodeLeader(ctx context.Context, self client.NodeInfo, dial client.DialFunc, leadership *nodeLeadership) {
	var c *client.Client
	defer func() {
		if c != nil {
			_ = c.Close()
		}
	}()
	ticker := time.NewTicker(nodeLeaderQueryInterval)
	defer ticker.Stop()
	wake := leadership.queryWake()
	var lastQuery time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-wake:
			if !lastQuery.IsZero() {
				if wait := nodeLeaderQueryWakeCoalesce - time.Since(lastQuery); wait > 0 {
					timer := time.NewTimer(wait)
					select {
					case <-ctx.Done():
						timer.Stop()
						return
					case <-timer.C:
					}
				}
			}
		}
		began := time.Now()
		lastQuery = began
		ask, cancel := context.WithTimeout(ctx, nodeLeaderQueryInterval)
		var err error
		if c == nil {
			c, err = client.New(ask, self.Address, client.WithDialFunc(dial))
		}
		if err == nil {
			err = askNodeLeader(ask, c, self.ID, began, leadership)
		}
		cancel()
		if err != nil && c != nil {
			// A call cut by its deadline leaves the connection unusable.
			_ = c.Close()
			c = nil
		}
	}
}

func askNodeLeader(ctx context.Context, c *client.Client, self uint64, began time.Time, leadership *nodeLeadership) error {
	leader, err := c.Leader(ctx)
	if err != nil {
		return err
	}
	var leaderID uint64
	var leaderAddr string
	if leader != nil {
		leaderID = leader.ID
		leaderAddr = leader.Address
	}
	leadership.answeredSelf(began, leaderID != 0 && leaderID == self)
	servers, err := c.Cluster(ctx)
	if err != nil {
		return err
	}
	// A member missing from its node's configuration is not a voter there.
	voter := false
	for _, server := range servers {
		if server.ID == self {
			voter = server.Role == client.Voter
		}
	}
	leadership.answeredLeader(began, leaderID, leaderAddr, voter, true)
	return nil
}
