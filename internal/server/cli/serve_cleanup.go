package cli

import (
	"context"
	"errors"
	"fmt"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// closeServerResources preserves a cleanup failure even when Run handled its
// cancellation cleanly. When close returns an uncoded error, wrap it with a
// cluster member stop code naming close_server_resources so the exit log
// always carries a step and code.
func closeServerResources(runErr error, close func() error) error {
	if err := close(); err != nil {
		var pe *messages.ProductError
		if errors.As(err, &pe) {
			return errors.Join(runErr, fmt.Errorf("close server resources: %w", err))
		}
		code := messages.ErrorClusterMemberStopFailed
		if errors.Is(err, context.DeadlineExceeded) {
			code = messages.ErrorClusterMemberStopTimedOut
		}
		wrapped := messages.WrapProductError(code, fmt.Sprintf("close server resources: %v", err), map[string]any{"step": "close_server_resources"}, err)
		return errors.Join(runErr, wrapped)
	}
	return runErr
}
