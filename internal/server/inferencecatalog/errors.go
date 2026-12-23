package inferencecatalog

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Kind is what a refusal of the template library is to its caller; the API
// maps it onto an HTTP status.
type Kind int

const (
	// KindInternal: the server failed (a store read or write).
	KindInternal Kind = iota
	// KindInvalid: the request is wrong, or the template it names cannot make
	// a valid package; sending it again fails again.
	KindInvalid
	// KindConflict: what the library or its users hold now refuses it.
	KindConflict
	// KindNotFound: there is no such template or spec.
	KindNotFound
	// KindUnreadable: an official package this server cannot read, validate or
	// store, most often because a newer server is needed. Like KindInvalid,
	// sending it again fails again.
	KindUnreadable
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

// conflict marks err as refused by what the library or its users hold.
func conflict(err error) error { return &kindError{kind: KindConflict, err: err} }

// notFound marks err as the template or spec not existing.
func notFound(err error) error { return &kindError{kind: KindNotFound, err: err} }

// unreadable marks err as what is wrong with an official package here.
func unreadable(err error) error { return &kindError{kind: KindUnreadable, err: err} }

// internal marks err as the server's own failure.
func internal(err error) error { return &kindError{kind: KindInternal, err: err} }

func productError(code, fallback string, params map[string]any) error {
	return messages.NewProductError(code, fallback, params)
}

// DocumentInvalid is err as an import answers it: a product error as itself,
// anything else (the parser's or validator's text) as CATALOG_INVALID, the
// code the evaluate endpoint gives the same document.
func DocumentInvalid(err error) error {
	var product *messages.ProductError
	if errors.As(err, &product) {
		return err
	}
	return messages.WrapProductError(messages.ErrorCatalogInvalid, err.Error(), map[string]any{"detail": err.Error()}, err)
}
