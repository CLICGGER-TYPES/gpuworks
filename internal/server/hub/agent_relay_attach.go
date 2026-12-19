package hub

import (
	"bufio"
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	yamux "github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/proto"
)

type relayVerdict int

const (
	relayRetry relayVerdict = iota
	relayRetryNow
	relayAttached
	relayRefused
)

// attachOnce opens a session with the serving member and repeats the agent's
// hello. The first time, the member's answer is buffered until both Registered
// and server Hello have arrived before writing them to the agent: if the
// target changes leader or drops the connection without an explicit reject
// before answering, the relay keeps the agent's connection and retries on the
// serving member instead of dropping the agent into reconnect backoff. A later
// time the agent is already registered: the member's confirmation is read and
// kept from it, and an explicit reject ends the agent's connection.
func (a *relayedAgent) attachOnce(ctx context.Context) (*relayEnd, relayVerdict) {
	attachCtx, cancelAttach := context.WithTimeout(ctx, relayOpenTimeout)
	var targetMoved atomic.Bool
	stopDialWatch := a.watchAttachDialTarget(attachCtx, cancelAttach, &targetMoved)
	conn, target, ok, err := a.relay.attach(attachCtx, a.lane, a.sessionID, a.remote)
	stopDialWatch()
	cancelAttach()
	if err != nil || !ok {
		if a.gone() {
			return nil, relayRefused
		}
		if targetMoved.Load() {
			return nil, relayRetryNow
		}
		return nil, relayRetry
	}
	if a.gone() {
		// The agent went while the session was being opened: repeating its
		// hello would register a session for an agent that is gone.
		_ = conn.Close()
		return nil, relayRefused
	}
	profile := proto.LaneData
	if a.lane == proto.LaneCtrl {
		profile = proto.LaneCtrl
	}
	sess, err := yamux.Client(conn, laneYamuxConfig(profile, nil), nil)
	if err != nil {
		_ = conn.Close()
		return nil, relayRetry
	}
	end := &relayEnd{target: target, conn: conn, sess: sess, gone: make(chan struct{})}
	targetMoved.Store(false)
	stopHandshakeWatch := a.watchAttachHandshake(ctx, end, &targetMoved)
	openCtx, cancelOpen := context.WithTimeout(ctx, relayOpenTimeout)
	ctrl, err := sess.OpenStream(openCtx)
	cancelOpen()
	if err != nil {
		stopHandshakeWatch()
		end.close()
		if a.gone() {
			return nil, relayRefused
		}
		if targetMoved.Load() {
			return nil, relayRetryNow
		}
		return nil, relayRetry
	}
	end.ctrl = ctrl
	if _, err := ctrl.Write(append(append([]byte(nil), a.header...), a.hello...)); err != nil {
		stopHandshakeWatch()
		end.close()
		if a.gone() {
			return nil, relayRefused
		}
		if targetMoved.Load() {
			return nil, relayRetryNow
		}
		return nil, relayRetry
	}
	in := bufio.NewReaderSize(ctrl, 64<<10)
	// The handshake answer is `registered` then the member's own hello, or a
	// single `reject`. Buffer both positive lines before forwarding to the
	// agent so a mid-handshake drop without reject can cleanly retry on the
	// next leader without corrupting the agent's stream.
	var reply [2][]byte
	for answered := 0; answered < 2; answered++ {
		line, err := relayLine(in)
		if err != nil {
			stopHandshakeWatch()
			end.close()
			if a.once || a.gone() {
				return nil, relayRefused
			}
			if targetMoved.Load() {
				return nil, relayRetryNow
			}
			return nil, relayRetry
		}
		var env proto.Envelope
		_ = json.Unmarshal(line, &env)
		if env.T == proto.TReject {
			stopHandshakeWatch()
			_ = a.writeAgent(line)
			end.close()
			return nil, relayRefused
		}
		reply[answered] = line
	}
	stopHandshakeWatch()
	if a.gone() {
		end.close()
		return nil, relayRefused
	}
	if !a.attached {
		for _, line := range reply {
			if a.writeAgent(line) != nil {
				end.close()
				return nil, relayRefused
			}
		}
	}
	a.attached = true
	a.mu.Lock()
	if a.gone() {
		// close ran meanwhile and saw no session to end: end this one.
		a.mu.Unlock()
		end.close()
		return nil, relayRefused
	}
	a.current = end
	changed := a.changed
	a.changed = make(chan struct{})
	a.mu.Unlock()
	close(changed)
	go a.memberLines(end, in)
	go a.memberStreams(end)
	return end, relayAttached
}

// watchAttachDialTarget cancels an in-flight dial to a dead or superseded
// leader as soon as a.relay.target names a different serving member.
func (a *relayedAgent) watchAttachDialTarget(ctx context.Context, cancel context.CancelFunc, targetMoved *atomic.Bool) func() {
	if a.relay.target == nil {
		return func() {}
	}
	initialTarget, initialKnown := a.relay.target()
	if !initialKnown {
		return func() {}
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(relayTargetRecheck)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if serving, known := a.relay.target(); known && serving != initialTarget {
					targetMoved.Store(true)
					cancel()
					return
				}
			}
		}
	}()
	return func() {
		close(done)
		wg.Wait()
	}
}

// watchAttachHandshake closes end while attachOnce is waiting for the serving
// member's handshake reply if the agent disconnects (ctx.Done) or if the
// serving member changes (a.relay.target != end.target). Waiting for the
// watcher to exit before returning ensures it cannot close an attached end.
func (a *relayedAgent) watchAttachHandshake(ctx context.Context, end *relayEnd, targetMoved *atomic.Bool) func() {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var ticker *time.Ticker
		var tickCh <-chan time.Time
		if a.relay.target != nil {
			ticker = time.NewTicker(relayTargetRecheck)
			defer ticker.Stop()
			tickCh = ticker.C
		}
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				end.close()
				return
			case <-tickCh:
				if serving, known := a.relay.target(); known && serving != end.target {
					if mover, ok := end.conn.(relayMover); ok {
						mover.MoveAway()
					}
					targetMoved.Store(true)
					end.close()
					return
				}
			}
		}
	}()
	return func() {
		close(done)
		wg.Wait()
	}
}
