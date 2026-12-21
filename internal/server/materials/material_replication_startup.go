//go:build linux && dqlite

package materials

import (
	"context"
	"errors"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// materialStartupFailure retains a live rejection while allowing the original
// repair. Cancellation, including withdrawal from invalidation, stops repair.
func (s *Service) MaterialStartupFailure(ctx context.Context, err error) (error, bool) {
	var rejected error
	live := materialCycleHasLiveCause(err)
	if _, joined := materialmodel.JoinedBranches(err); errors.Is(err, ErrSourceUnpublished) && !joined && ctx.Err() == nil {
		return nil, false
	}
	if live && ReplicationFailureInvalidates(err) {
		s.invalidateOutcome(materialmodel.CloseMaterialStartup, PassOutcomeOf(err).Verdict())
		rejected = err
	}
	if canceled := ctx.Err(); canceled != nil {
		if live {
			return errors.Join(err, canceled), true
		}
		return canceled, true
	}
	return rejected, false
}

// Without a startup veto, preserve both error identity and its classification.
func StartupResult(rejected, err error) error {
	if rejected == nil {
		return err
	}
	return errors.Join(rejected, err)
}
