package benchexec

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Kind is what a use case's refusal is to its caller: the request is wrong,
// the present state of the run or its target refuses it, there is no such run,
// the caller is not known, the server cannot do it, or the server failed. The API maps it onto an HTTP status.
type Kind int

const (
	// KindInternal: the server failed, or what it did is not confirmed.
	KindInternal Kind = iota
	// KindInvalid: the request itself is wrong, or asks for what the node its
	// load comes from cannot do; sending it again fails again.
	KindInvalid
	// KindConflict: the run, or the target of a new one, cannot take the
	// request in the state it is in.
	KindConflict
	// KindNotFound: the run does not exist for the caller.
	KindNotFound
	// KindUnauthenticated: the request names no caller, and what it asks for
	// is done as one.
	KindUnauthenticated
	// KindUnavailable: this server cannot do it as it is set up, and nothing
	// ran; the error is a *messages.Refusal.
	KindUnavailable
)

// kindError is an error with the Kind its caller should read it as.
type kindError struct {
	kind Kind
	err  error
}

func (e *kindError) Error() string { return e.err.Error() }
func (e *kindError) Unwrap() error { return e.err }

// KindOf is the Kind err was refused with; an error that names none is
// internal.
func KindOf(err error) Kind {
	var k *kindError
	if errors.As(err, &k) {
		return k.kind
	}
	return KindInternal
}

// invalid marks err as a wrong request.
func invalid(err error) error { return &kindError{kind: KindInvalid, err: err} }

// conflict marks err as refused by the present state of the run or its target.
func conflict(err error) error { return &kindError{kind: KindConflict, err: err} }

// notFound marks err as the run not existing.
func notFound(err error) error { return &kindError{kind: KindNotFound, err: err} }

// unauthenticated marks err as the request naming no caller.
func unauthenticated(err error) error { return &kindError{kind: KindUnauthenticated, err: err} }

// unavailable marks refusal as what this server cannot do.
func unavailable(refusal *messages.Refusal) error {
	return &kindError{kind: KindUnavailable, err: refusal}
}

// internal marks err as the server's own failure.
func internal(err error) error { return &kindError{kind: KindInternal, err: err} }

func productError(code, fallback string, params map[string]any) error {
	return messages.NewProductError(code, fallback, params)
}

// InvalidParameter refuses one field of a request: field is its path in the
// request, reason the English text.
func InvalidParameter(field, reason string) error {
	return invalid(productError(messages.ErrorBenchmarkParameterInvalid, reason, map[string]any{"field": field}))
}
