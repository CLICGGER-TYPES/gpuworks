//go:build !linux || !dqlite

package app

import (
	"context"
	"time"
)

// fetchBenchmarkTokenizer has no member to fetch from on a server without
// the cluster runtime.
func (a *App) fetchBenchmarkTokenizer(context.Context, string) ([]byte, error) {
	return nil, ErrNotClusterMember
}

func (a *App) benchmarkTokenizerRetryInterval() time.Duration { return 0 }
