package memberdata

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// A fetch nothing served is one of three outcomes, told apart by type and
// each counting the members asked; any other error, a canceled fetch among
// them, is none of them (ADR 0148 decision 8).
func TestFetchFailedKnowsTheThreeOutcomesOfAFetchNothingServed(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		failed bool
		tried  int
	}{
		"no verdict":           {&NoVerdictError{Answers: 1, Tried: 3}, true, 3},
		"read forbidden":       {&ReadForbiddenError{Refused: 2, Tried: 2}, true, 2},
		"not held":             {&NotHeldError{Tried: 4}, true, 4},
		"bare not held":        {ErrNotHeld, true, 0},
		"wrapped no verdict":   {fmt.Errorf("logo: %w", &NoVerdictError{Tried: 1}), true, 1},
		"wrapped read refused": {fmt.Errorf("logo: %w", &ReadForbiddenError{Tried: 5}), true, 5},
		"canceled":             {context.Canceled, false, 0},
		"other bytes":          {errors.New("the member answered with other bytes"), false, 0},
		"nil":                  {nil, false, 0},
	} {
		if got := FetchFailed(tc.err); got != tc.failed {
			t.Errorf("%s: failed %t, want %t", name, got, tc.failed)
		}
		if got := FetchTried(tc.err); got != tc.tried {
			t.Errorf("%s: tried %d, want %d", name, got, tc.tried)
		}
	}
}
