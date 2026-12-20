//go:build linux && dqlite

package app

import (
	"context"
	"log/slog"
	"math/bits"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// gateWordCodes is the refusal code of each reason the gate and the material
// proof name differently in the readiness log line; their other reasons are
// the codes themselves.
var gateWordCodes = map[string]string{
	"expired":      refusalProofExpired,
	"stopped":      refusalProofStopped,
	"run_canceled": refusalProofRunCanceled,
	"headroom":     refusalProofHeadroom,
}

// refusalCodeOf is the refusal code of a reason given as a code or in the
// gate's own word; a reason neither list has is "other".
func refusalCodeOf(reason string) string {
	if code, ok := gateWordCodes[reason]; ok {
		return code
	}
	if slices.Contains(businessRefusalCodes, reason) {
		return reason
	}
	return refusalOther
}

// businessRecoveryLogEvery is the least time between two lines that say
// business is served again: a member that alternates between refusing and
// serving leaves one line per interval, with everything refused since the
// line before.
const businessRecoveryLogEvery = 10 * time.Second

// businessRefusals counts the business requests this process refused, by
// reason, and reports them. A run is the refusals between two such lines.
// Within a run each reason is logged at its first, second, fourth, eighth
// refusal and so on, so every incident starts with a line whatever came
// before it. A request that is served costs one atomic read.
type businessRefusals struct {
	log atomic.Pointer[slog.Logger]
	// open is set by a refusal and cleared by the next served request.
	open atomic.Bool
	// epoch increments on every refusal so a request admitted before a refusal
	// run cannot close that run when it finishes later (GWKS-897).
	epoch atomic.Uint64
	// recoveryEvery replaces businessRecoveryLogEvery in tests.
	recoveryEvery time.Duration

	mu       sync.Mutex
	total    map[string]uint64 // since the process started
	run      map[string]uint64 // in the current run
	runStart time.Time
	runCount uint64
	reported time.Time // the last recovery line
	pending  bool      // a recovery line is scheduled
}

// newBusinessRefusals is a member's record. A member keeps one for as long
// as its process runs, across the generations of its business, and hands it
// to whatever answers business requests: the gate, the member handler and
// the forwarder. A nil record names reasons and counts nothing.
func newBusinessRefusals() *businessRefusals { return &businessRefusals{} }

func (b *businessRefusals) logger() *slog.Logger {
	if log := b.log.Load(); log != nil {
		return log
	}
	return slog.Default()
}

func (b *businessRefusals) every() time.Duration {
	if b.recoveryEvery != 0 {
		return b.recoveryEvery
	}
	return businessRecoveryLogEvery
}

// record counts one refusal.
func (b *businessRefusals) record(reason string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.total == nil {
		b.total, b.run = map[string]uint64{}, map[string]uint64{}
	}
	b.total[reason]++
	b.run[reason]++
	inRun, total := b.run[reason], b.total[reason]
	if b.runCount == 0 {
		b.runStart = time.Now()
	}
	b.runCount++
	b.epoch.Add(1)
	b.open.Store(true)
	b.mu.Unlock()
	if bits.OnesCount64(inRun) == 1 {
		b.logger().Warn("refused a business request", "reason", reason, "refused", inRun, "since_start", total)
	}
}

type admittedRefusalEpochKey struct{}

// withAdmittedRefusalEpoch stamps the current refusal epoch on r's context the
// first time a request passes business admission. A request admitted before a
// later refusal carries an older epoch and cannot log recovery when it finishes.
func withAdmittedRefusalEpoch(r *http.Request, b *businessRefusals) *http.Request {
	if r == nil || b == nil {
		return r
	}
	if _, ok := r.Context().Value(admittedRefusalEpochKey{}).(uint64); ok {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), admittedRefusalEpochKey{}, b.currentEpoch()))
}

func admittedRefusalEpoch(ctx context.Context) (uint64, bool) {
	if ctx == nil {
		return 0, false
	}
	epoch, ok := ctx.Value(admittedRefusalEpochKey{}).(uint64)
	return epoch, ok
}

func (b *businessRefusals) currentEpoch() uint64 {
	if b == nil {
		return 0
	}
	return b.epoch.Load()
}

// served notes that business is served again after a refusal.
func (b *businessRefusals) served() {
	b.servedAt(b.currentEpoch())
}

// servedAt notes that a request admitted at admittedEpoch was served. If any
// refusal was recorded after admittedEpoch, the request was already in flight
// before business closed and does not end the refusal run (GWKS-897).
// It reports whether the request was admitted at the current refusal epoch.
func (b *businessRefusals) servedAt(admittedEpoch uint64) bool {
	if b == nil {
		return true
	}
	if b.epoch.Load() != admittedEpoch {
		return false
	}
	if !b.open.Load() {
		return b.epoch.Load() == admittedEpoch
	}
	b.mu.Lock()
	if b.epoch.Load() != admittedEpoch {
		b.mu.Unlock()
		return false
	}
	if !b.open.Load() {
		b.mu.Unlock()
		return true
	}
	b.open.Store(false)
	if wait := b.every() - time.Since(b.reported); !b.reported.IsZero() && wait > 0 {
		// Too soon after the last line: say it once the interval is over,
		// unless business is being refused again by then.
		if !b.pending {
			b.pending = true
			time.AfterFunc(wait, b.reportLater)
		}
		b.mu.Unlock()
		return true
	}
	b.reportLocked()
	return true
}

func (b *businessRefusals) reportLater() {
	b.mu.Lock()
	b.pending = false
	if b.open.Load() {
		// Refusing again: the next served request reports the whole run.
		b.mu.Unlock()
		return
	}
	b.reportLocked()
}

// reportLocked ends the run and logs it. It unlocks b.mu.
func (b *businessRefusals) reportLocked() {
	refused, lasted := b.runCount, time.Since(b.runStart)
	b.runCount = 0
	clear(b.run)
	if refused != 0 {
		b.reported = time.Now()
	}
	b.mu.Unlock()
	if refused == 0 {
		return
	}
	b.logger().Info("business served again after refusals", "refused", refused,
		"lasted_ms", float64(lasted)/float64(time.Millisecond))
}

// snapshot is the count per reason since the process started.
func (b *businessRefusals) snapshot() map[string]uint64 {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]uint64, len(b.total))
	for reason, n := range b.total {
		out[reason] = n
	}
	return out
}

// serving marks every request that reaches next as served.
func (b *businessRefusals) serving(next http.Handler) http.Handler {
	if next == nil {
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !memberProbe(r) {
			if admitted, ok := admittedRefusalEpoch(r.Context()); ok {
				b.servedAt(admitted)
			} else {
				b.served()
			}
		}
		next.ServeHTTP(w, r)
	})
}

// mark names the reason on the response and counts it. A probe asks about
// the member and is not business: it gets the header and no count.
func (b *businessRefusals) mark(w http.ResponseWriter, r *http.Request, reason string) {
	if !slices.Contains(businessRefusalCodes, reason) {
		reason = refusalOther
	}
	w.Header().Set(businessRefusalHeader, reason)
	if r != nil && memberProbe(r) {
		return
	}
	b.record(reason)
}

// refuse answers as a closed member does and says why.
func (b *businessRefusals) refuse(w http.ResponseWriter, r *http.Request, reason string) {
	b.mark(w, r, reason)
	answerNotReady(w)
}

// answerNotReady is a closed member's answer, without a reason or a count:
// 503 CLUSTER_MEMBER_NOT_READY, with the refusal code mark set in the header
// (ADR 0109 decision 15, ADR 0147 decision 2). When the state passes by
// itself it says when to ask again: an agent's connect comes back after the
// Retry-After instead of its growing backoff. A state an operator has to end
// (the refusal code is one that persists) says nothing about when, and the
// agent keeps its backoff.
//
// Connection: close asks the client (and HTTP/2 via GOAWAY) not to reuse this
// TCP connection: behind a Layer-4 TCP entry, a kept-alive connection would
// stay pinned to this unready member even after readyz removes it from the
// entry's pool, so a Retry-After retry or later request would keep hitting it.
func answerNotReady(w http.ResponseWriter) {
	reason := w.Header().Get(businessRefusalHeader)
	w.Header().Set("Connection", "close")
	refusal := messages.Retryable(messages.ErrorClusterMemberNotReady, proto.ConnectRetryAfterSeconds*time.Second, nil, memberNotReadyText)
	if proto.RefusalPersists(reason) {
		refusal = messages.Persistent(messages.ErrorClusterMemberNotReady, nil, memberNotReadyText)
	}
	messages.WriteRefusal(w, refusal.Because(reason))
}

// memberNotReadyText is CLUSTER_MEMBER_NOT_READY's English fallback.
const memberNotReadyText = "member business service is not ready"
