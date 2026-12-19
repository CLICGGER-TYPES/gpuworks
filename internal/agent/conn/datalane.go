package conn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/version"
	"gpuworks.ai/gpuworks/internal/wsconn"
)

// Data-lane reconnect backoff, mirroring the ctrl reconnect policy in
// internal/agent/app (newBackoff(1s, 30s), jittered exponential, and the first
// reconnect after a connection that served for a while immediate: attempt 0
// here, a 0-250ms jitter there). Package conn cannot import app, so the policy
// is duplicated here; keep the two in step.
const (
	dataLaneBackoffBase = 1 * time.Second
	dataLaneBackoffMax  = 30 * time.Second
	// Fast-redial window after a previously-serving data lane drops without a
	// retire notice (e.g. killed leader or network cut during election,
	// GWKS-937). The first redial is immediate; transient election failures
	// (502/503/504 or transport errors) then retry every [500ms, 1000ms) for
	// up to dropFastRetryWindow so the lane reattaches within <= 3 s once a
	// new leader appears, before falling back to exponential backoff.
	dropFastRetryBase   = 500 * time.Millisecond
	dropFastRetryJitter = 500 * time.Millisecond
	dropFastRetryWindow = 10 * time.Second
)

// dataLaneAckWait bounds the wait for the server's one line after the data
// hello. A server answers within its 3 s wait for the session plus one read
// of the node token; one that does not answer by then is not going to (a
// member cut off from the majority whose read waits for it, GWKS-921), and
// the lane is dialled again through the entry instead of waiting for the
// cut to heal.
const dataLaneAckWait = 10 * time.Second

// errServerEndedSession ends a ctrl connection whose data lane was turned away
// as stale_session: the server no longer holds the connection's session. A
// leader that ended a relayed session (relay_lost) cannot say so over a
// relaying member cut from it, and the member holds the agent's connection
// until its own stretched floor (ADR 0110 decision 10.3); the data lane,
// redialled through a member that reaches the leader, learns it first.
var errServerEndedSession = errors.New("the server holds no session for this connection")

// runDataLane opens and maintains the dedicated data lane for the lifetime of
// ctx (the ctrl connection). It dials, authenticates with a DataHello, and on
// success layers a data-profile yamux client, then serves inbound data-plane
// streams until the lane drops; it then reconnects with backoff. It never
// touches the ctrl session, so a flapping data lane cannot disturb control
// traffic. A server that rejects the hello ends one attempt, and the next
// backoff round tries again, with one exception: a stale_session outside the
// quick retries after a retirement says the leader holds no session under
// this connection's id, so the ctrl connection is dead to the server whatever
// it looks like here, and endCtrl ends it (errServerEndedSession) for the
// agent to register again (ADR 0110 decision 10.9).
func (c *Conn) runDataLane(ctx context.Context, endCtrl context.CancelCauseFunc) {
	attempt := 0
	// retireFastUntil ends the quick retries that follow a lane the server
	// retired (ADR 0096) and gates stale_session (ADR 0110 decision 10.9).
	// dropFastUntil ends the bounded fast-redial window after a serving lane
	// drops without a retire notice (GWKS-937); it does not suppress
	// stale_session ending ctrl.
	var retireFastUntil time.Time
	var dropFastUntil time.Time
	for {
		if ctx.Err() != nil {
			return
		}
		started := c.nowForRedial()
		err := c.dialDataLane(ctx)
		if ctx.Err() != nil {
			return
		}
		var delay time.Duration
		switch {
		case errors.Is(err, errDataLaneRetired):
			// The server retired the lane; it keeps serving its tunnels
			// while the replacement is dialed after a short random wait, so
			// a fleet notified at once does not dial in lockstep.
			err, attempt = nil, 0
			retireFastUntil = c.nowForRedial().Add(retireFastRetryWindow)
			dropFastUntil = time.Time{}
			delay = retireRedialDelay()
		case err != nil:
			var rej *RejectError
			if errors.As(err, &rej) {
				// A reject is mostly transient state (a leader change still
				// settling); log at debug and retry. A stale_session outside
				// a retirement's quick retries is not, below.
				c.log.Debug("data lane rejected", "reason", safeRejectReason(rej.Reason))
			} else {
				c.log.Debug("data lane ended", "err", safeConnectionError(err))
			}
			// An attempt that started inside a retirement's quick retries
			// is the cluster settling on its leader, however long the
			// leader's wait for the session (dataHelloSessionWait) held it.
			if staleSession(err) && !started.Before(retireFastUntil) {
				c.log.Info("the server holds no session for this connection; registering again")
				c.emitDataConnectionFailure(err, time.Time{})
				endCtrl(errServerEndedSession)
				return
			}
			now := c.nowForRedial()
			delay, attempt = dataLaneRedialDelayWithDrop(err, attempt, now.Before(retireFastUntil), now.Before(dropFastUntil))
		default:
			// A clean return means a serving lane closed without a retire
			// notice (e.g. killed leader or cut path): retry immediately once
			// and keep a bounded fast-redial window for transient election
			// failures (502/503/504/transport) before falling back to
			// exponential backoff (GWKS-937).
			attempt = 0
			retireFastUntil = time.Time{}
			dropFastUntil = c.nowForRedial().Add(dropFastRetryWindow)
		}
		if err != nil {
			c.emitDataConnectionFailure(err, c.nowForRedial().Add(delay))
		}
		if !c.waitRedial(ctx, delay) {
			return
		}
	}
}

func (c *Conn) nowForRedial() time.Time {
	if c.redialNow != nil {
		return c.redialNow()
	}
	return time.Now()
}

// dataLaneRedialDelay is the wait after a failed data-lane attempt and the
// backoff attempt it leaves, in this order: while a retirement's window lasts
// (ADR 0096) a cluster settling on its leader is retried quickly, since a
// member's view of the new leader may lag the retirement, and that window is
// shorter than any Retry-After; a refusal that says to come back later waits
// what it says and starts the backoff again; anything else backs off.
func dataLaneRedialDelay(err error, attempt int, inRetireWindow bool) (time.Duration, int) {
	return dataLaneRedialDelayWithDrop(err, attempt, inRetireWindow, false)
}

func dataLaneRedialDelayWithDrop(err error, attempt int, inRetireWindow, inDropWindow bool) (time.Duration, int) {
	if inRetireWindow && retireRetryable(err) {
		return retireFastRetryDelay(), attempt
	}
	if inDropWindow && dropFastRetryable(err) {
		return dropFastRetryDelay(), attempt
	}
	if d, ok := RetryLaterDelay(err); ok {
		return d, 0
	}
	attempt++
	return dataLaneBackoff(attempt), attempt
}

func dropFastRetryDelay() time.Duration {
	return dropFastRetryBase + time.Duration(rand.Int63n(int64(dropFastRetryJitter)))
}

// dropFastRetryable reports whether a failed redial after a previously-serving
// data lane dropped without a retire notice is a transient failure during
// leader election (502/503/504, Retry-After refusals, or transport/dial/timeout
// errors), rather than a rejection or persistent refusal from the control plane.
func dropFastRetryable(err error) bool {
	if err == nil {
		return false
	}
	var rej *RejectError
	if errors.As(err, &rej) {
		return false
	}
	var refused *AnsweredRefusalError
	if errors.As(err, &refused) {
		return false
	}
	var later *RetryLaterError
	if errors.As(err, &later) {
		return later.Status == http.StatusServiceUnavailable
	}
	var dial *dataLaneDialError
	if errors.As(err, &dial) {
		return dial.status == http.StatusBadGateway ||
			dial.status == http.StatusServiceUnavailable ||
			dial.status == http.StatusGatewayTimeout
	}
	return true
}

// waitRedial waits d before the next data-lane attempt; false when ctx ended
// first.
func (c *Conn) waitRedial(ctx context.Context, d time.Duration) bool {
	if c.redialWait != nil {
		return c.redialWait(ctx, d)
	}
	return sleepContext(ctx, d)
}

// sleepContext waits d, or until ctx ends; false when ctx ended first.
func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// dialDataLane performs one data-lane connection attempt: dial, DataHello, wait
// for ack (or reject), then run the data-profile yamux client until it closes.
func (c *Conn) dialDataLane(ctx context.Context) (err error) {
	client, observation := c.observeHTTPClient(http.DefaultClient, false)
	stage := "dial"
	attempt := fmt.Sprintf("%016x%016x", time.Now().UnixNano(), connectionAttemptSequence.Add(1))
	defer func() {
		if err != nil && !errors.Is(err, errDataLaneRetired) {
			observed := observation.current()
			if stage == "dial" && observed != "" {
				stage = observed
			}
			err = &connectionFailure{reason: connectionReason(err), cause: err, stage: stage, attempt: attempt}
		}
	}()
	wsURL := toWSURL(c.creds.ServerURL) + "/api/v1/agent/connect?lane=data"
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	dialCtx = observation.context(dialCtx)
	//nolint:bodyclose // coder/websocket.Dial owns handshake bodies; NetConn below owns the upgraded connection.
	ws, resp, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPClient: client,
		HTTPHeader: http.Header{"User-Agent": []string{"gpuworks-agent/" + version.Version}},
	})
	if err != nil {
		// An old server has no data route: it answers non-101. Report it once so
		// the operator sees single-lane operation, then let backoff keep it quiet.
		if resp != nil {
			return &dataLaneDialError{status: resp.StatusCode, err: retryLaterOf(resp, err, time.Now())}
		}
		return err
	}
	ws.SetReadLimit(-1)
	netConn := wsconn.WrapCloseNow(websocket.NetConn(context.Background(), ws, websocket.MessageBinary), ws.CloseNow)
	// Until the yamux session owns the connection, this attempt closes it on
	// return and when the ctrl connection ends.
	owned := false
	defer func() {
		if !owned {
			_ = netConn.Close()
		}
	}()
	stopClose := make(chan struct{})
	stopHandshake := sync.OnceFunc(func() { close(stopClose) })
	defer stopHandshake()
	go func() {
		select {
		case <-ctx.Done():
			_ = netConn.Close()
		case <-stopClose:
		}
	}()

	stage = "hello"
	hello := proto.DataHello{NodeToken: c.creds.NodeToken, SessionID: c.sessionID}
	line, err := json.Marshal(hello)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	if _, err := netConn.Write(line); err != nil {
		return err
	}

	// The server replies with exactly one line before yamux: an ack on success
	// or a reject envelope on failure.
	stage = "wait_registered"
	ackLate := time.AfterFunc(dataLaneAckWait, func() { _ = netConn.Close() })
	respLine, err := readLine(netConn)
	if !ackLate.Stop() {
		// The connection was closed under the read, whatever it returned.
		return fmt.Errorf("the server did not answer the data lane hello within %s: %w", dataLaneAckWait, context.DeadlineExceeded)
	}
	if err != nil {
		return err
	}
	var env proto.Envelope
	if err := json.Unmarshal(respLine, &env); err != nil {
		return err
	}
	var laneID string
	switch env.T {
	case proto.TDataAck:
		// proceed to yamux; an older server's ack has no body
		var ack proto.DataAck
		if len(env.D) > 0 && json.Unmarshal(env.D, &ack) == nil {
			laneID = ack.LaneID
		}
	case proto.TReject:
		var rej proto.Reject
		_ = json.Unmarshal(env.D, &rej)
		return &RejectError{Reason: rej.Reason, Detail: rej.Detail}
	default:
		return errors.New("data lane: unexpected reply " + env.T)
	}

	stage = "yamux"
	ycfg := laneYamuxConfig(proto.LaneData, io.Discard)
	stopHandshake()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	data, err := yamux.Client(netConn, ycfg, nil)
	if err != nil {
		return err
	}
	// The lane may outlive this attempt as a retiring lane (ADR 0096), so
	// from here only the lane's own close closes the connection.
	owned = true
	retired := c.watchLaneRetire()
	c.setDataSess(data, laneID)
	c.log.Info("data lane connected")
	stage = "session"

	// Serve server-initiated data-plane streams on the lane until it closes,
	// also after it retires: its tunnels and any open already on its way
	// are served to their end.
	closed := make(chan error, 1)
	go func() {
		for {
			stream, err := data.AcceptStream()
			if err != nil {
				closed <- err
				return
			}
			go c.handleStream(ctx, stream)
		}
	}()
	select {
	case err := <-closed:
		select {
		case <-retired:
			// The notice came first; the retired lane then closed with no
			// stream left on it.
			return errDataLaneRetired
		default:
		}
		c.clearDataSess(data)
		if ctx.Err() == nil {
			c.emitDataConnectionFailure(&connectionFailure{reason: "transport", cause: err, stage: stage, attempt: attempt}, time.Time{})
		}
		return nil // lane closed; caller decides whether to reconnect
	case <-retired:
		return errDataLaneRetired
	case <-ctx.Done():
		// The ctrl connection ended: the lane retires instead of closing
		// with it, and the next connection dials its own. An agent set to
		// behave as an older one closes it.
		if !c.retiresDataLane() {
			c.clearDataSess(data)
			return nil
		}
		c.retireDataLane(data, false)
		return nil
	}
}

func (c *Conn) setDataSess(s *yamux.Session, laneID string) {
	c.dataMu.Lock()
	old := c.dataSess
	c.dataSess, c.dataLaneID = s, laneID
	if s != nil {
		c.dataEver = true
	}
	c.dataMu.Unlock()
	if old != nil && old != s {
		_ = old.Close()
	}
}

func (c *Conn) clearDataSess(s *yamux.Session) {
	c.dataMu.Lock()
	if c.dataSess == s {
		c.dataSess, c.dataLaneID = nil, ""
	}
	c.dataMu.Unlock()
	_ = s.Close()
}

// handleDataLaneLost closes the current data lane when it is the lane the
// server says it found dead (proto.TDataLaneLost): its attempt then returns
// and a new lane is dialed at once. The server closed its end already; on
// the cut path that close never arrives, so without the notice this end
// would wait for the lane's keepalive. A notice naming another lane, or
// none, is ignored: the lane it named was replaced meanwhile.
func (c *Conn) handleDataLaneLost(env proto.Envelope) {
	var lost proto.DataLaneLost
	if err := json.Unmarshal(env.D, &lost); err != nil || lost.LaneID == "" {
		c.log.Debug("bad data.lane_lost")
		return
	}
	c.dataMu.Lock()
	lane := c.dataSess
	if lane == nil || c.dataLaneID != lost.LaneID {
		c.dataMu.Unlock()
		return
	}
	c.dataSess, c.dataLaneID = nil, ""
	c.dataMu.Unlock()
	c.log.Info("the server found the data lane dead; dialing a new one")
	_ = lane.Close()
}

// closeDataLane tears down any live data lane. Called when a server_dial ctrl
// connection ends so its data lane never outlives its parent; an agent_dial
// connection retires its lane instead (endDataLane).
func (c *Conn) closeDataLane() {
	c.dataMu.Lock()
	s := c.dataSess
	c.dataSess, c.dataLaneID = nil, ""
	c.dataMu.Unlock()
	if s != nil {
		_ = s.Close()
	}
}

// dataLaneBackoff is a jittered exponential backoff matching the ctrl policy.
func dataLaneBackoff(attempt int) time.Duration {
	if attempt <= 0 {
		return 0
	}
	d := dataLaneBackoffBase
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= dataLaneBackoffMax {
			d = dataLaneBackoffMax
			break
		}
	}
	// Full jitter over [d/2, d].
	half := d / 2
	return half + time.Duration(rand.Int63n(int64(half)+1))
}

// dataLaneDialError distinguishes a non-101 answer (old server without the data
// route) from a transport failure, so the caller can log it distinctly.
type dataLaneDialError struct {
	status int
	err    error
}

func (e *dataLaneDialError) Error() string { return e.err.Error() }
func (e *dataLaneDialError) Unwrap() error { return e.err }
