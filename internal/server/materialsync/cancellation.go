package materialsync

import "errors"

// OnlyCancellation reports whether err contains only the cancellation that
// stopped the current material operation. Independent cleanup errors remain
// live so callers can report them.
func OnlyCancellation(err, cancellation error) bool {
	if err == nil || cancellation == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !OnlyCancellation(cause, cancellation) {
				return false
			}
		}
		return true
	}
	if wrapped := errors.Unwrap(err); wrapped != nil {
		return OnlyCancellation(wrapped, cancellation)
	}
	return errors.Is(err, cancellation)
}
