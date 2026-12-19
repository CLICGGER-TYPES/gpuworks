package messages

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// Cluster codes of ADR 0147 decision 1 and ADR 0109 decision 15.
const (
	// ErrorClusterMemberNotReady is a control-plane member's refusal while
	// its business is closed: the request did not run here. The refusal
	// code in the X-Gpuworks-Refusal header says why; it is a diagnostic,
	// not a param (ADR 0109 decision 15).
	ErrorClusterMemberNotReady = "CLUSTER_MEMBER_NOT_READY"
	// ErrorClusterWriteOutcomeUnknown is a write that may have taken effect:
	// it failed after it may have committed. It is never a Refusal and is
	// always answered 500, without Retry-After; a client reads back before
	// doing it again (ADR 0147 decision 1).
	ErrorClusterWriteOutcomeUnknown = "CLUSTER_WRITE_OUTCOME_UNKNOWN"
	// ErrorClusterLeaderChanging is a statement the cluster database did not
	// run because it was changing its leader: no leader at the dial, or a
	// connection lost on a read, a BEGIN or a statement of a transaction
	// whose COMMIT was not sent. A Refusal, retryable after 1 s (ADR 0147
	// decision 3 A).
	ErrorClusterLeaderChanging = "CLUSTER_LEADER_CHANGING"
	// ErrorClusterDatabaseBusy is a statement the cluster database did not run
	// because waiting before work began (writer admission queue, pool
	// connection, leader search, or BEGIN) reached its upper bound: nothing
	// was written. A Refusal, retryable after 2 s, with waited_ms in params
	// (ADR 0147 decisions 3 A and 4).
	ErrorClusterDatabaseBusy = "CLUSTER_DATABASE_BUSY"
	// ErrorNodeSessionReconnecting is a refusal when a node is still recorded
	// online in the store but its agent session has not yet re-registered on
	// this control-plane member during a leadership-takeover or reconnect grace
	// window. A Refusal, retryable after 1 s, with node in params (ADR 0067,
	// ADR 0147).
	ErrorNodeSessionReconnecting = "NODE_SESSION_RECONNECTING"
	// ErrorNodeReconnecting is a node-scoped read RPC that could not complete
	// within the request wait budget while the agent session is temporarily
	// unreachable or reconnecting: nothing changed on the node. A Refusal,
	// retryable after 2 s, with node in params (ADR 0147 decision 3 A, GWKS-908).
	ErrorNodeReconnecting = "NODE_RECONNECTING"
)

// NodeSessionReconnectingRefusal returns the retryable 503 refusal for a node
// that is still recorded online in the store while its agent session is
// reconnecting to this control-plane member.
func NodeSessionReconnectingRefusal(nodeUUID string) *Refusal {
	return Retryable(
		ErrorNodeSessionReconnecting,
		time.Second,
		map[string]any{"node": nodeUUID},
		"node "+nodeUUID+" is reconnecting its agent session; try again",
	).Because("node_session_reconnecting")
}

// Refusal is the one way to say that a request was not served here now and
// that nothing of it ran (ADR 0147 decision 1). It is a product error: an
// errors.As for *ProductError finds its code and params.
//
// RetryAfter above zero says the state ends by itself and the request may be
// sent again after it; zero says someone has to act, and a client does not
// retry. Reason is the diagnostic refusal code (lower_snake) the
// X-Gpuworks-Refusal header carries; it never goes into the body.
type Refusal struct {
	RetryAfter time.Duration
	Reason     string

	product *ProductError
}

// Retryable is a refusal for a state that ends by itself: the request may be
// sent again after after.
func Retryable(code string, after time.Duration, params map[string]any, fallback string) *Refusal {
	return &Refusal{RetryAfter: after, product: NewProductError(code, fallback, params)}
}

// Persistent is a refusal for a state someone has to end: no Retry-After.
func Persistent(code string, params map[string]any, fallback string) *Refusal {
	return &Refusal{product: NewProductError(code, fallback, params)}
}

// Because is r with the diagnostic refusal code reason.
func (r *Refusal) Because(reason string) *Refusal {
	out := r.clone()
	out.Reason = reason
	return out
}

// Wrapping is r with cause behind it, for errors.Is and errors.As.
func (r *Refusal) Wrapping(cause error) *Refusal {
	out := r.clone()
	out.product = WrapProductError(r.product.code, r.product.fallback, r.product.params, cause)
	return out
}

func (r *Refusal) clone() *Refusal {
	out := *r
	return &out
}

func (r *Refusal) Error() string          { return r.product.Error() }
func (r *Refusal) Code() string           { return r.product.Code() }
func (r *Refusal) Params() map[string]any { return r.product.Params() }

// Unwrap is the refusal's product error, and through it the cause.
func (r *Refusal) Unwrap() error { return r.product }

// Retry reports whether the client may send the request again by itself.
func (r *Refusal) Retry() bool { return r.RetryAfter > 0 }

// RetryAfterSeconds is the Retry-After header value: whole seconds rounded
// up, at least 1; 0 when the refusal is not retryable.
func (r *Refusal) RetryAfterSeconds() int {
	if !r.Retry() {
		return 0
	}
	return max(int((r.RetryAfter+time.Second-1)/time.Second), 1)
}

// refusalBody is the wire body of a refusal (ADR 0147 decision 2). Retry
// has the meaning of the field of the same name that ends a log follow.
type refusalBody struct {
	Code   string         `json:"code"`
	Error  string         `json:"error"`
	Params map[string]any `json:"params,omitempty"`
	Retry  bool           `json:"retry"`
}

func setRetryAfter(h http.Header, seconds int) {
	if seconds > 0 {
		h.Set("Retry-After", strconv.Itoa(seconds))
	} else {
		h.Del("Retry-After")
	}
}

// WriteRateLimited writes a 429 Too Many Requests response with Cache-Control:
// no-store and Retry-After through the central header writer.
func WriteRateLimited(w http.ResponseWriter, after time.Duration, code, msg string) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	seconds := max(int((after+time.Second-1)/time.Second), 1)
	setRetryAfter(h, seconds)
	body, _ := json.Marshal(map[string]string{"code": code, "error": msg})
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write(append(body, '\n'))
}

// WriteRefusal answers r: 503 with the refusal's JSON body, Retry-After when
// it is retryable, the refusal header when it has a reason, and neither
// otherwise, whatever the handler set before. It is the only writer of a
// refusal on the management side (ADR 0147 decision 2); the gateway writes
// the same type in OpenAI's error shape.
func WriteRefusal(w http.ResponseWriter, r *Refusal) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	setRetryAfter(h, r.RetryAfterSeconds())
	if r.Reason != "" {
		h.Set(proto.RefusalHeader, r.Reason)
	} else {
		h.Del(proto.RefusalHeader)
	}
	body, _ := json.Marshal(refusalBody{Code: r.Code(), Error: r.Error(), Params: r.Params(), Retry: r.Retry()})
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write(append(body, '\n'))
}

// outcomeUnknownBody is the wire body of CLUSTER_WRITE_OUTCOME_UNKNOWN when
// written directly at a cluster boundary such as a request drain cut
// (ADR 0147 decisions 1 and 2). It never carries retry.
type outcomeUnknownBody struct {
	Code   string         `json:"code"`
	Error  string         `json:"error"`
	Params map[string]any `json:"params,omitempty"`
}

// WriteOutcomeUnknown answers a request that was refused after work may
// already have taken effect: 500 CLUSTER_WRITE_OUTCOME_UNKNOWN, with
// refused_code in params when refusedCode is non-empty, and never Retry-After
// or X-Gpuworks-Refusal, whatever was set before (ADR 0147 decisions 1 and 2).
func WriteOutcomeUnknown(w http.ResponseWriter, refusedCode string) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Del("Retry-After")
	h.Del(proto.RefusalHeader)
	msg := "the request may have taken effect before the cluster refused it; read the result back before doing it again"
	var params map[string]any
	if refusedCode != "" {
		msg = "the request may have taken effect before the cluster refused it (" + refusedCode + "); read the result back before doing it again"
		params = map[string]any{"refused_code": refusedCode}
	}
	body, _ := json.Marshal(outcomeUnknownBody{Code: ErrorClusterWriteOutcomeUnknown, Error: msg, Params: params})
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = w.Write(append(body, '\n'))
}

// Cause is what the innermost product error or refusal in err's chain was
// made from: the database's or the network's own error behind a cluster
// code. Its text is for the server's log, never the wire: it can name a
// member's database address or carry the driver's words, and the answer
// carries the code and its fixed text instead (ADR 0147 decision 3 A). Nil
// when no product error in the chain wraps a cause.
func Cause(err error) error {
	var cause error
	product := false
	for e := err; e != nil; e = errors.Unwrap(e) {
		switch e.(type) {
		case *ProductError, *Refusal:
			product, cause = true, nil
		default:
			if product && cause == nil {
				cause = e
			}
		}
	}
	return cause
}
