package slurmcluster

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster/slurmmodel"
)

// Kind is what a use case's refusal is to its caller; the API maps it onto an
// HTTP status.
type Kind int

const (
	// KindInternal: the server failed (a store read or write, an entry whose
	// stored settings the scripts cannot carry).
	KindInternal Kind = iota
	// KindInvalid: the request itself is wrong; sending it again fails again.
	KindInvalid
	// KindConflict: another entry has what the request asks for, what the
	// entry or its nodes are used for keeps them, or the platform cannot run
	// the entry's setup itself.
	KindConflict
	// KindNotFound: there is no such entry, token or code.
	KindNotFound
	// KindUpstream: the cloud, or the cluster's manager node behind it, did
	// not complete what the request needs of it.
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

func internal(err error) error { return &kindError{kind: KindInternal, err: err} }

// invalid refuses one field of a request, by its JSON name.
func invalid(field, reason string) error {
	return &kindError{kind: KindInvalid, err: messages.NewProductError(messages.ErrorSlurmClusterInvalid, field+": "+reason,
		map[string]any{"field": field, "reason": reason})}
}

func conflict(code, fallback string, params map[string]any) error {
	return &kindError{kind: KindConflict, err: messages.NewProductError(code, fallback, params)}
}

// lookup is a failed read of one entry: KindNotFound when there is no such
// entry or token, else KindInternal.
func lookup(err error) error {
	if errors.Is(err, slurmmodel.ErrNotFound) || errors.Is(err, slurmmodel.ErrTokenUnknown) {
		return &kindError{kind: KindNotFound, err: err}
	}
	return internal(err)
}
