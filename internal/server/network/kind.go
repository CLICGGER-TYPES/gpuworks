package network

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Kind is what a refused test of a network is to its caller; the refusal
// itself is a ProductError. The API maps the Kind onto an HTTP status. The
// changes to networks refuse with errors of their own (InvalidError and the
// Err values), which carry no Kind.
type Kind int

const (
	// KindInternal: the server failed (a store read or write).
	KindInternal Kind = iota
	// KindInvalid: the request itself is wrong; sending it again fails again.
	KindInvalid
	// KindConflict: a test of the network is running already.
	KindConflict
	// KindNotFound: the network does not exist.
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

func withKind(kind Kind, err error) error { return &kindError{kind: kind, err: err} }

// internal marks err as the server's own failure.
func internal(err error) error { return withKind(KindInternal, err) }

// invalidTest refuses a test request that is wrong.
func invalidTest(code, fallback string, params map[string]any) error {
	return withKind(KindInvalid, messages.NewProductError(code, fallback, params))
}

// networkNotFound refuses a request for a network that does not exist.
func networkNotFound() error {
	return withKind(KindNotFound, messages.NewProductError(messages.ErrorNetworkNotFound, "network not found", nil))
}
