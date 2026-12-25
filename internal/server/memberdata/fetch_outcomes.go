package memberdata

import (
	"errors"
	"fmt"
)

// A fetch of bytes from the members that may hold them has four outcomes
// (ADR 0148 decision 8): served, no verdict, a coded refusal of every
// holder that answered, and not held (ErrNotHeld). The two types below are
// the middle two. They are told apart by type, never by their text.

// NoVerdictError is a fetch that nothing served while a holder gave no
// verdict: it answered 503 or 429, its body broke off or came short, or
// holders disagreed (a coded refusal next to a not held). Its holders are
// there and only closed for now, so the caller asks again later.
type NoVerdictError struct {
	// Answers counts the holders that gave no verdict, a disagreement
	// counted as one.
	Answers int
	// Tried counts the members asked, as NotHeldError counts them.
	Tried int
	Err   error
}

func (e *NoVerdictError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("no holder gave a verdict on the file (%d without one)", e.Answers)
	}
	return fmt.Sprintf("no holder gave a verdict on the file (%d without one): %v", e.Answers, e.Err)
}

func (e *NoVerdictError) Unwrap() error { return e.Err }

// ReadForbiddenError is a fetch that at least one holder refused with
// MATERIAL_READ_FORBIDDEN, every other holder asked having refused the same
// way or being unreachable.
type ReadForbiddenError struct {
	// Refused counts the holders that refused.
	Refused int
	// Tried counts the members asked, as NotHeldError counts them.
	Tried int
	Err   error
}

func (e *ReadForbiddenError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("the holders refused to serve the file (%d refused)", e.Refused)
	}
	return fmt.Sprintf("the holders refused to serve the file (%d refused): %v", e.Refused, e.Err)
}

func (e *ReadForbiddenError) Unwrap() error { return e.Err }

// FetchFailed reports whether err is one of the three outcomes of a fetch
// nothing served: a *NoVerdictError, a *ReadForbiddenError or ErrNotHeld. A
// consumer maps each to its own code and never closes the member for it
// (ADR 0148 decision 5).
func FetchFailed(err error) bool {
	var noVerdict *NoVerdictError
	var forbidden *ReadForbiddenError
	return errors.As(err, &noVerdict) || errors.As(err, &forbidden) || errors.Is(err, ErrNotHeld)
}

// FetchTried is the number of members a fetch nothing served asked, from
// whichever of the three outcomes err is; 0 for any other error.
func FetchTried(err error) int {
	var noVerdict *NoVerdictError
	var forbidden *ReadForbiddenError
	var notHeld *NotHeldError
	switch {
	case errors.As(err, &noVerdict):
		return noVerdict.Tried
	case errors.As(err, &forbidden):
		return forbidden.Tried
	case errors.As(err, &notHeld):
		return notHeld.Tried
	}
	return 0
}
