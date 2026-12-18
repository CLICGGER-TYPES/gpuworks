package api

import (
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// A presented platform token the store could not check (a read failed, as it
// does while the control plane's database changes leader) is not an invalid
// token: the client is told to send the request again, not to replace its
// token. The /v1 gateway answers an API key it could not check the same way
// (proxy/key_check.go).

// platformTokenCheckRetryAfterSeconds is the Retry-After of a request whose
// token could not be checked. A leader change settles within seconds, and a
// cluster entry may already have sent the retry to another member.
const platformTokenCheckRetryAfterSeconds = 2

// platformTokenCheckLogInterval bounds the log of failed token checks to one
// line per interval: a store outage fails every request at once, and the line
// that is written counts the ones it stands for.
const platformTokenCheckLogInterval = 10 * time.Second

// platformTokenUncheckedFallback is the English text of the 503. The code is
// the generic SERVICE_UNAVAILABLE, so the text names nothing specific to a
// token (ADR 0067).
const platformTokenUncheckedFallback = "the service cannot answer right now; send the request again"

// platformTokenUnchecked is authenticateIdentity's error for a platform token
// the store could not check. It is never an identity: the request is refused
// with 503, and the store's error is kept for the log.
type platformTokenUnchecked struct{ err error }

func (e *platformTokenUnchecked) Error() string {
	return "platform token could not be checked: " + e.err.Error()
}

func (e *platformTokenUnchecked) Unwrap() error { return e.err }

// platformTokenCheckLog is the rate limit of that log; the zero value logs the
// first failure.
type platformTokenCheckLog struct {
	mu         sync.Mutex
	last       time.Time
	suppressed int
}

func (l *platformTokenCheckLog) failed(log *slog.Logger, err error) {
	if log == nil {
		return
	}
	l.mu.Lock()
	now := time.Now().UTC()
	if !l.last.IsZero() && now.Sub(l.last) < platformTokenCheckLogInterval {
		l.suppressed++
		l.mu.Unlock()
		return
	}
	suppressed := l.suppressed
	l.last, l.suppressed = now, 0
	l.mu.Unlock()
	log.Warn("api could not check the platform token; answered 503",
		"suppressed_since_last", suppressed, "err", err)
}

// writePlatformTokenUnchecked answers a request whose platform token could not
// be checked, when err is that; it reports whether it answered.
func (a *apiHandlers) writePlatformTokenUnchecked(w http.ResponseWriter, err error) bool {
	var unchecked *platformTokenUnchecked
	if !errors.As(err, &unchecked) {
		return false
	}
	a.platformTokenCheckLog.failed(a.d.Log, unchecked.err)
	// Nothing ran: the check is before the handler (ADR 0147 decision 2).
	writeErr(w, http.StatusServiceUnavailable, messages.Retryable(messages.ErrorServiceUnavailable, platformTokenCheckRetryAfterSeconds*time.Second, nil, platformTokenUncheckedFallback))
	return true
}
