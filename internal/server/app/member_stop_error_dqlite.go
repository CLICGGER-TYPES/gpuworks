//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// memberStopError logs the failing cluster-member shutdown step with its stable
// product error code and wraps cause in a *messages.ProductError so the server
// exit log records both the step (and drain substep when known) and the code,
// while preserving cause for errors.Is/As and prefix for callers.
func memberStopError(log *slog.Logger, step, substep, prefix string, cause error) error {
	if cause == nil {
		return nil
	}
	var existing *messages.ProductError
	if errors.As(cause, &existing) {
		return fmt.Errorf("%s: %w", prefix, cause)
	}
	code := messages.ErrorClusterMemberStopFailed
	if errors.Is(cause, context.DeadlineExceeded) {
		code = messages.ErrorClusterMemberStopTimedOut
	}
	params := map[string]any{"step": step}
	detail := fmt.Sprintf("%s: %v", prefix, cause)
	if substep != "" {
		params["substep"] = substep
		detail = fmt.Sprintf("%s (substep %s): %v", prefix, substep, cause)
	}
	if log != nil {
		attrs := []any{"step", step, "code", code, "err", cause}
		if substep != "" {
			attrs = append(attrs, "substep", substep)
		}
		log.Error("cluster member stop step failed", attrs...)
	}
	return messages.WrapProductError(code, detail, params, cause)
}

// closedBusinessDrainStep returns the active drain sub-step of the retained
// business generation when available.
func (a *App) closedBusinessDrainStep() string {
	if a == nil {
		return ""
	}
	if reporter, ok := a.currentClosedBusiness().(interface{ DrainStep() string }); ok {
		return reporter.DrainStep()
	}
	return ""
}
