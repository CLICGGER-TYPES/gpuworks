package cardhealth

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Kind is what a use case's refusal is to its caller; the API maps it onto an
// HTTP status.
type Kind int

const (
	// KindInternal: the server failed (a store read).
	KindInternal Kind = iota
	// KindInvalid: the request itself is wrong; sending it again fails again.
	KindInvalid
	// KindConflict: the node cannot answer in the state it is in, or its
	// agent did not take the request.
	KindConflict
	// KindNotFound: the node could not be read.
	KindNotFound
	// KindBusy: too many requests are in flight; ask again shortly.
	KindBusy
	// KindUpstream: the agent gave no usable answer.
	KindUpstream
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

func refused(kind Kind, err error) error { return &kindError{kind: kind, err: err} }

// invalidField refuses one field of a request, by its name.
func invalidField(reason string, params map[string]any) error {
	return refused(KindInvalid, messages.NewProductError(messages.ErrorFieldInvalid, reason, params))
}

// unnamedCard refuses a request that has to name a card and does not.
func unnamedCard() error {
	return invalidField("pcie_bdf or uuid names the card", map[string]any{"field": "pcie_bdf"})
}

func unknownCheck(check string) error {
	return invalidField("check is not a card check", map[string]any{"field": "check", "detail": check})
}
