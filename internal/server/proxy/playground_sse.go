package proxy

import (
	"bufio"
	"context"
	"errors"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// playgroundSSEKeepalive is how often an idle Playground SSE response sends a
// comment heartbeat so clients detect a dead connection (such as after VIP
// failover) within seconds instead of hanging until their read timeout.
// Only Playground routes use this; external /v1 OpenAI streams stay untouched.
var playgroundSSEKeepalive = 2 * time.Second

// sseCommentPing is an SSE comment frame (ignored by standard SSE parsers and
// OpenAI stream readers) that resets transport/client silence watchdogs.
var sseCommentPing = []byte(": ping\n\n")

// playgroundSSEHeartbeatWriter wraps a Playground http.ResponseWriter and,
// once a 200 text/event-stream response starts, writes and flushes an SSE
// comment heartbeat whenever the upstream produces no bytes for interval.
// All writes and flushes are serialized with mu, and Close waits for the
// heartbeat goroutine to exit before the handler returns.
type playgroundSSEHeartbeatWriter struct {
	w        http.ResponseWriter
	ctx      context.Context
	interval time.Duration

	mu       sync.Mutex
	started  bool
	closed   bool
	hasBody  bool
	tail     [4]byte
	tailLen  int
	activity chan struct{}
	stop     chan struct{}
	done     chan struct{}
}

func newPlaygroundSSEHeartbeatWriter(w http.ResponseWriter, ctx context.Context, interval time.Duration) *playgroundSSEHeartbeatWriter {
	return &playgroundSSEHeartbeatWriter{
		w:        w,
		ctx:      ctx,
		interval: interval,
	}
}

func (h *playgroundSSEHeartbeatWriter) Header() http.Header {
	return h.w.Header()
}

func (h *playgroundSSEHeartbeatWriter) WriteHeader(statusCode int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.writeHeaderLocked(statusCode)
}

func (h *playgroundSSEHeartbeatWriter) writeHeaderLocked(statusCode int) {
	if h.started || h.closed {
		return
	}
	h.started = true
	sse := statusCode == http.StatusOK && isEventStreamContentType(h.w.Header().Get("Content-Type"))
	if sse && h.w.Header().Get("X-Accel-Buffering") == "" {
		// Prevent buffering proxies from holding heartbeats back.
		h.w.Header().Set("X-Accel-Buffering", "no")
	}
	h.w.WriteHeader(statusCode)
	if sse && h.interval > 0 {
		flushResponseWriter(h.w)
		h.activity = make(chan struct{}, 1)
		h.stop = make(chan struct{})
		h.done = make(chan struct{})
		go h.runHeartbeat(h.activity, h.stop, h.done)
	}
}

func (h *playgroundSSEHeartbeatWriter) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return 0, http.ErrHandlerTimeout
	}
	if !h.started {
		h.writeHeaderLocked(http.StatusOK)
	}
	n, err := h.w.Write(p)
	if n > 0 {
		h.hasBody = true
		h.recordTailLocked(p[:n])
		if h.activity != nil {
			select {
			case h.activity <- struct{}{}:
			default:
			}
		}
	}
	return n, err
}

// Flush serializes flushes with heartbeat writes so httputil.ReverseProxy
// (which checks http.Flusher before Unwrap) never races the heartbeat goroutine.
func (h *playgroundSSEHeartbeatWriter) Flush() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	flushResponseWriter(h.w)
}

// Hijack supports WebSocket upgrades on Playground routes (such as realtime),
// which are never text/event-stream and therefore never start a heartbeat.
func (h *playgroundSSEHeartbeatWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := h.w.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijack not supported")
	}
	return hj.Hijack()
}

// Close stops the heartbeat goroutine and waits for it to finish so no write
// can occur after the HTTP handler returns.
func (h *playgroundSSEHeartbeatWriter) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	stop, done := h.stop, h.done
	h.mu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
}

func (h *playgroundSSEHeartbeatWriter) runHeartbeat(activity <-chan struct{}, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	timer := time.NewTimer(h.interval)
	defer timer.Stop()
	for {
		select {
		case <-stop:
			return
		case <-h.ctx.Done():
			return
		case <-activity:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(h.interval)
		case <-timer.C:
			h.mu.Lock()
			if h.closed || h.ctx.Err() != nil {
				h.mu.Unlock()
				return
			}
			var err error
			if h.atFrameBoundaryLocked() {
				_, err = h.w.Write(sseCommentPing)
				if err == nil {
					flushResponseWriter(h.w)
				}
			}
			h.mu.Unlock()
			if err != nil {
				return
			}
			timer.Reset(h.interval)
		}
	}
}

func (h *playgroundSSEHeartbeatWriter) recordTailLocked(p []byte) {
	if len(p) >= len(h.tail) {
		copy(h.tail[:], p[len(p)-len(h.tail):])
		h.tailLen = len(h.tail)
		return
	}
	keep := h.tailLen + len(p)
	if keep > len(h.tail) {
		drop := keep - len(h.tail)
		copy(h.tail[:], h.tail[drop:h.tailLen])
		h.tailLen -= drop
	}
	copy(h.tail[h.tailLen:], p)
	h.tailLen += len(p)
}

// atFrameBoundaryLocked reports whether emitting a standalone SSE comment frame
// cannot split an in-progress upstream SSE event line.
func (h *playgroundSSEHeartbeatWriter) atFrameBoundaryLocked() bool {
	if !h.hasBody {
		return true
	}
	b := h.tail[:h.tailLen]
	if len(b) >= 2 && b[len(b)-2] == '\n' && b[len(b)-1] == '\n' {
		return true
	}
	if len(b) >= 4 && b[len(b)-4] == '\r' && b[len(b)-3] == '\n' && b[len(b)-2] == '\r' && b[len(b)-1] == '\n' {
		return true
	}
	return false
}

func isEventStreamContentType(ct string) bool {
	if ct == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err == nil {
		return strings.EqualFold(mediaType, "text/event-stream")
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(ct)), "text/event-stream")
}

func flushResponseWriter(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}
