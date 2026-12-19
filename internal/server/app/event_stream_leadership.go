package app

import "sync"

var closedLeaderStream = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// eventStreamLeadership broadcasts leadership loss and business-generation
// shutdown to open /api/v1/events SSE streams on a control-plane cluster
// member so clients reconnect to the new leader instead of staying silently
// attached to a former leader's idle in-process bus.
type eventStreamLeadership struct {
	mu     sync.Mutex
	ended  chan struct{}
	closed bool
}

// watch returns a channel that closes when notifyLost or stop fires, plus
// whether this member is currently serving as leader. When serving is non-nil
// and returns false, watch returns an already-closed channel and leading=false
// so the caller refuses before writing SSE headers.
func (l *eventStreamLeadership) watch(serving func() bool) (<-chan struct{}, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return closedLeaderStream, false
	}
	if serving != nil && !serving() {
		return closedLeaderStream, false
	}
	if l.ended == nil {
		l.ended = make(chan struct{})
	}
	return l.ended, true
}

// notifyLost wakes every currently open event stream on this member because
// leadership moved away or became unknown. Future streams opened if this
// member later regains leadership receive a fresh channel.
func (l *eventStreamLeadership) notifyLost() {
	l.mu.Lock()
	if l.ended != nil {
		close(l.ended)
		l.ended = nil
	}
	l.mu.Unlock()
}

// stop permanently closes current and future event stream watches for this
// business generation.
func (l *eventStreamLeadership) stop() {
	l.mu.Lock()
	l.closed = true
	if l.ended != nil {
		close(l.ended)
		l.ended = nil
	}
	l.mu.Unlock()
}
