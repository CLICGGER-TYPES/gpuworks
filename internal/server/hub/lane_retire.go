package hub

import (
	"context"
	"fmt"
	"net"
	"sync/atomic"
	"time"

	"github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/proto"
)

// A data lane the hub stops using is retired instead of closed when its agent
// declared proto.CapDataLaneRetire (ADR 0096), so the inference streams
// (tunnel) already open on it run to their own end:
//
//   - the lane is taken off its session first, so dataLaneRoute no longer
//     sees it and no new stream opens on it;
//   - a lane.retire stream tells the agent, on the retired lane itself, to
//     dial a new one;
//   - every other stream open on it is reset (only tunnel survives), and a
//     stream the agent opens on it afterwards is reset at accept;
//   - it closes once no stream is left, looked at once a second. There is no
//     time limit and no GoAway: go-yamux closes a whole session on receiving
//     a normal GoAway, which would end the streams being kept;
//   - a lane another member forwarded, or a direct lane on a cluster member
//     (directLaneChecked), closes too once it stops answering pings (and, for
//     a direct lane, stops delivering bytes; relay_liveness.go): the streams
//     it is kept for cannot finish on a path that no longer carries, such as
//     one cut after a VIP move or reconnect elsewhere (ADR 0110 decision 10,
//     GWKS-885). A direct lane on a single server is left to the yamux
//     keepalive: a slow uplink would pass for a dead path.
//
// A lane retires when its session ends for a reason whose policy retires
// (End, session_end.go: the ctrl connection ending, a failed ctrl write, the
// member no longer leading, a new session replacing it), and when a new data
// lane replaces the session's (attachData). A session whose agent did not
// declare the capability closes its lane instead.
// The lane's WebSocket stays bound to the session work (ServeWS), and
// serveDataLane keeps waiting on its CloseChan, so StopSessions and process
// exit still close a retired lane.

// Reasons a lane retires, as logged.
const (
	retireLeaderChanged   = "leader_changed"
	retireSessionReplaced = "session_replaced"
	retireLaneReplaced    = "lane_replaced"
	retireSessionClosed   = "session_closed"
)

// laneRetireNoticeTimeout bounds opening the lane.retire stream, which comes
// before the lane's other streams are reset. Opening a stream on a healthy
// lane takes one round trip; one that cannot within it is not healthy, is
// still retired, and ends when its keepalive fails or its streams do. A test
// lengthens it, so a slow scheduler does not pass for an unhealthy lane.
var laneRetireNoticeTimeout atomic.Int64 // time.Duration

// laneRetirePoll is how often a retired lane is checked for open streams; a
// test shortens it.
var laneRetirePoll atomic.Int64 // time.Duration

func init() {
	laneRetirePoll.Store(int64(time.Second))
	laneRetireNoticeTimeout.Store(int64(2 * time.Second))
}

// laneStreamResetter is a stream open on a data lane that a retirement
// resets: a laneStream the server opened or a telemetry stream it accepted.
type laneStreamResetter interface{ Reset() error }

// laneRecord is what a session keeps about one of its data lanes beyond the
// yamux session: the non-tunnel streams open on it, without their kinds
// (yamux only knows stream ids). A recorded lane that is no longer the
// session's data lane takes no new stream: it is retired, or closing.
// Guarded by the session's dataMu.
type laneRecord struct {
	open map[laneStreamResetter]struct{}
	// viaMemberRoute: another member forwarded the lane, so it is pinged
	// while current (watchCurrentLane) and while it retires
	// (drainRetiredLane).
	viaMemberRoute bool
	// checkedDirect: a direct lane on a cluster member (directLaneChecked),
	// judged on pongs and bytes delivered (activity, with no leg reading)
	// both while current and while retiring (GWKS-885). A direct lane on a
	// single server leaves both flags false and retires without a time limit
	// (ADR 0096).
	checkedDirect bool
	activity      *laneActivity
	// current is open while a checked lane (a forwarded one, or a direct one
	// on a cluster member, directLaneChecked) is the session's data lane and
	// closed when it stops being so (takeOffLocked), which ends the check of
	// the current lane. Nil for a lane that is not checked.
	current chan struct{}
}

// laneRecords maps each data lane of a session to its record.
type laneRecords map[*yamux.Session]*laneRecord

// recordLaneLocked starts the record of a lane being attached. Callers hold
// dataMu.
func (s *Session) recordLaneLocked(lane *yamux.Session) {
	if s.lanes == nil {
		s.lanes = laneRecords{}
	}
	if s.lanes[lane] == nil {
		s.lanes[lane] = &laneRecord{open: map[laneStreamResetter]struct{}{}}
	}
}

// takeOffLocked records that lane stopped being the session's data lane:
// its current-lane check, if any, ends. Callers hold dataMu and take the
// lane off s.data in the same critical section.
func (s *Session) takeOffLocked(lane *yamux.Session) {
	if rec := s.lanes[lane]; rec != nil && rec.current != nil {
		close(rec.current)
		rec.current = nil
	}
}

// forgetLane drops the record of a lane that has closed.
func (s *Session) forgetLane(lane *yamux.Session) {
	s.dataMu.Lock()
	delete(s.lanes, lane)
	s.dataMu.Unlock()
}

// noteLaneStream records a non-tunnel stream open on lane. For a session that
// retires its lanes it reports false when the lane is no longer the
// session's: the caller resets the stream. A session that does not keeps
// today's behaviour: the stream is kept, and fails as its closed lane does.
func (s *Session) noteLaneStream(lane *yamux.Session, stream laneStreamResetter) bool {
	s.dataMu.Lock()
	defer s.dataMu.Unlock()
	rec := s.lanes[lane]
	if rec == nil {
		return true // not a lane this session attached; it lives and dies with it
	}
	if s.data != lane && s.retiresLanes() {
		return false
	}
	rec.open[stream] = struct{}{}
	return true
}

// dropLaneStream forgets a stream that ended.
func (s *Session) dropLaneStream(lane *yamux.Session, stream laneStreamResetter) {
	s.dataMu.Lock()
	if rec := s.lanes[lane]; rec != nil {
		delete(rec.open, stream)
	}
	s.dataMu.Unlock()
}

// laneRetired reports whether lane is a lane of this session that is no
// longer its data lane: retired, or closing. Only a session that retires its
// lanes has any; for another the answer is always false, as before.
func (s *Session) laneRetired(lane *yamux.Session) bool {
	if !s.retiresLanes() {
		return false
	}
	s.dataMu.Lock()
	defer s.dataMu.Unlock()
	return s.lanes[lane] != nil && s.data != lane
}

// newLaneStream wraps a stream openStream opened on a data lane. A tunnel is
// not recorded: it is the one kind a retirement keeps. Any other kind opened
// on a lane retired meanwhile is reset and reported unavailable, as a lane
// gone before the open would be.
func (s *Session) newLaneStream(conn net.Conn, lane *yamux.Session, kind string) (net.Conn, error) {
	ls := &laneStream{Conn: conn, sess: s, ysess: lane, reset: make(chan struct{})}
	if kind == proto.StreamTunnel {
		return ls, nil
	}
	if !s.noteLaneStream(lane, ls) {
		_ = ls.Reset()
		return nil, fmt.Errorf("%w: node %s data lane retired or replaced while the stream opened", ErrDataLaneUnavailable, s.NodeUUID)
	}
	ls.tracked = true
	return ls, nil
}

// retiresLanes reports whether this session retires the data lanes it stops
// using instead of closing them.
func (s *Session) retiresLanes() bool { return s.HasCap(proto.CapDataLaneRetire) }

// endReplacedLane ends a data lane attachData replaced: retired when the
// agent declared the capability, closed otherwise.
func (s *Session) endReplacedLane(old *yamux.Session) {
	s.endLane(old, retireLaneReplaced)
}

// retireLane retires a lane its caller took off the session (see the file
// comment); each lane is taken off once, so it is retired once. The notice,
// the resets and the wait run on the lane's own goroutine, counted in the
// session work; callers may hold the hub's lock.
func (s *Session) retireLane(lane *yamux.Session, reason string) {
	if lane.IsClosed() {
		return
	}
	s.dataMu.Lock()
	s.recordLaneLocked(lane)
	rec := s.lanes[lane]
	open := make([]laneStreamResetter, 0, len(rec.open))
	for stream := range rec.open {
		open = append(open, stream)
	}
	rec.open = map[laneStreamResetter]struct{}{}
	checked := rec.viaMemberRoute || rec.checkedDirect
	var activity *laneActivity
	if rec.checkedDirect {
		// Direct lanes count pongs and bytes delivered above WebSocket (no leg
		// reading); forwarded retiring lanes count pongs only so a live
		// follower-to-leader leg cannot mask a dead agent-to-follower path.
		activity = rec.activity
	}
	s.dataMu.Unlock()
	tunnels := max(lane.NumStreams()-len(open), 0)
	// Counted like the session's other work, through begin rather than
	// trackSessionWork: DropSessions runs on the member's leader observation,
	// outside any counted parent. Once StopSessions has begun nothing is
	// kept, and the lane closes with the rest.
	ctx, done, ok := s.hub.sessionWork.begin()
	if !ok {
		_ = lane.Close()
		return
	}
	s.hub.retiring.add(s.NodeUUID, s.nodeID, lane)
	go func() {
		defer done()
		defer s.hub.retiring.remove(s.NodeUUID, s.nodeID, lane)
		s.drainRetiredLane(ctx, lane, open, tunnels, reason, checked, activity)
	}()
}

// drainRetiredLane notifies the agent, resets the lane's non-tunnel streams,
// and closes the lane once it carries no stream. It returns when the lane
// closes, by itself or because the agent or the session work closed it. A
// checked lane (forwarded over the member route, or direct on a cluster
// member) is also closed once it stops answering pings (and, when activity is
// non-nil, delivering bytes).
func (s *Session) drainRetiredLane(sessions context.Context, lane *yamux.Session, open []laneStreamResetter, tunnels int, reason string, checked bool, activity *laneActivity) {
	defer s.forgetLane(lane)
	started := s.hub.now()
	ctx, cancel := context.WithTimeout(sessions, time.Duration(laneRetireNoticeTimeout.Load()))
	notice, _, err := writeStreamHeader(ctx, lane, proto.StreamHeader{Kind: proto.StreamLaneRetire})
	cancel()
	noticed := "failed"
	if err == nil {
		noticed = "sent"
		// Half-close: the notice stays on the lane until the agent closes its
		// end, which it does only after it has acted on the notice. A full
		// Close would drop the stream from the count at once, and the zero
		// check below could close the lane before the agent reads the notice
		// (it would then see a lane that ended, not one that retired).
		if half, ok := notice.(interface{ CloseWrite() error }); ok {
			_ = half.CloseWrite()
		} else {
			_ = notice.Close()
		}
	}
	for _, stream := range open {
		_ = stream.Reset()
	}
	s.hub.log.Info("data lane retiring", "node", s.NodeUUID, "session_id", s.sessionID, "reason", reason, "tunnel_streams", tunnels, "notice", noticed)
	defer func() {
		s.hub.log.Info("data lane retired", "node", s.NodeUUID, "session_id", s.sessionID, "reason", reason, "tunnel_streams", tunnels, "duration", s.hub.now().Sub(started))
	}()
	if checked {
		// The check returns once the lane closes, which every return below
		// either finds or does.
		stopped := make(chan struct{})
		defer func() { <-stopped }()
		go func() {
			defer close(stopped)
			if s.awaitSilence(lane, checkRetiringLane, activity, sessions.Done()) {
				// notice repeats what "data lane retiring" said: a notice
				// that was sent and is followed by this line may never have
				// reached the agent. streams counts every stream left on the
				// lane, the half-closed notice included.
				s.hub.log.Warn("retiring data lane stopped answering", "node", s.NodeUUID, "session_id", s.sessionID, "reason", reason, "streams", lane.NumStreams(), "notice", noticed)
				_ = lane.Close()
			}
		}()
	}
	ticker := time.NewTicker(time.Duration(laneRetirePoll.Load()))
	defer ticker.Stop()
	for {
		select {
		case <-lane.CloseChan():
			return
		case <-sessions.Done():
			// StopSessions: close the lane here rather than rely on the
			// lane's WebSocket being bound to the same context (ServeWS).
			_ = lane.Close()
			return
		case <-ticker.C:
		}
		if lane.NumStreams() == 0 {
			_ = lane.Close()
			return
		}
	}
}
