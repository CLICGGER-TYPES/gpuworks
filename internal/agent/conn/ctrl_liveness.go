package conn

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/libp2p/go-yamux/v5"
)

// errCtrlLivenessTimeout ends a dedicated control connection whose peer
// stopped answering yamux pings. On a blackholed socket where neither TCP FIN
// nor RST arrives (for example, an agent co-located with a keepalived VIP
// holder after the VIP moves to another member, GWKS-980), yamux's own
// keepalive would otherwise wait KeepAliveInterval + ConnectionWriteTimeout
// (up to 40 s). Dedicated ctrl lanes carry only small control lines and
// terminal frames—never bulk data transfers—so an unanswered ping bounds
// silent blackhole detection to <= 6 s (1 s interval + 5 s timeout).
//
// The 5 s timeout is intentionally strictly greater than the leader's 1 s + 3 s
// direct data-lane liveness window (ADR 0110 decision 10.8): a ~4 s transient
// cut that heals right after the data lane closes must preserve the control
// session so the agent reads data.lane_lost and attaches a new data lane on the
// same session instead of triggering session_replaced.
var errCtrlLivenessTimeout = errors.New("control connection stopped answering pings")

var (
	ctrlLivenessPingInterval atomic.Int64 // time.Duration
	ctrlLivenessPingTimeout  atomic.Int64 // time.Duration
)

func init() {
	ctrlLivenessPingInterval.Store(int64(time.Second))
	ctrlLivenessPingTimeout.Store(int64(5 * time.Second))
}

// watchCtrlLiveness pings a dedicated lane=ctrl yamux session on an interval
// and ends the control connection if a ping goes unanswered for
// ctrlLivenessPingTimeout.
func (c *Conn) watchCtrlLiveness(ctx context.Context, ysess *yamux.Session, endCtrl context.CancelCauseFunc) {
	for {
		interval := time.Duration(ctrlLivenessPingInterval.Load())
		wait := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			wait.Stop()
			return
		case <-ysess.CloseChan():
			wait.Stop()
			return
		case <-wait.C:
		}
		answered := make(chan error, 1)
		go func() {
			_, err := ysess.Ping()
			answered <- err
		}()
		timeout := time.Duration(ctrlLivenessPingTimeout.Load())
		deadline := time.NewTimer(timeout)
		select {
		case <-ctx.Done():
			deadline.Stop()
			return
		case <-ysess.CloseChan():
			deadline.Stop()
			return
		case err := <-answered:
			deadline.Stop()
			if err != nil {
				if !ysess.IsClosed() {
					c.log.Warn("control connection stopped answering pings; reconnecting", "unanswered_for", timeout, "err", safeConnectionError(err))
					endCtrl(errCtrlLivenessTimeout)
					_ = ysess.Close()
				}
				return
			}
		case <-deadline.C:
			if ctx.Err() != nil || ysess.IsClosed() {
				return
			}
			c.log.Warn("control connection stopped answering pings; reconnecting", "unanswered_for", timeout)
			endCtrl(errCtrlLivenessTimeout)
			_ = ysess.Close()
			return
		}
	}
}
