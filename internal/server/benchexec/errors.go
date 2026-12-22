package benchexec

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Kind is what a use case's refusal is to its caller: the run's present
// state refuses it, there is no such run, or the server failed. The API maps
// it onto an HTTP status.
type Kind int

const (
	// KindInternal: the server failed, or what it did is not confirmed.
	KindInternal Kind = iota
	// KindConflict: the run cannot take the request in the state it is in.
	KindConflict
	// KindNotFound: the run does not exist for the caller.
	KindNotFound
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

// conflict marks err as refused by the run's present state.
func conflict(err error) error { return &kindError{kind: KindConflict, err: err} }

// notFound marks err as the run not existing.
func notFound(err error) error { return &kindError{kind: KindNotFound, err: err} }

// internal marks err as the server's own failure.
func internal(err error) error { return &kindError{kind: KindInternal, err: err} }

func productError(code, fallback string, params map[string]any) error {
	return messages.NewProductError(code, fallback, params)
}
