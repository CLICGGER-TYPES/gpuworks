package recovery

import (
	"time"

	"gpuworks.ai/gpuworks/internal/backoff"
)

// Backoff returns initial*multiplier^(attempts-1), capped at max.
func Backoff(attempts int, initial time.Duration, multiplier float64, max time.Duration) time.Duration {
	return backoff.Exponential(attempts, initial, multiplier, max)
}
