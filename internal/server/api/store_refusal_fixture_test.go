package api

import (
	"errors"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// storeLeaderChanging is the store's CLUSTER_LEADER_CHANGING exactly as a
// cluster member builds it (leaderChanging in
// internal/server/store/cluster_answer_dqlite.go, which only the dqlite
// build compiles): retryable after a second, its fixed text, no refusal
// reason, the driver's error wrapped.
func storeLeaderChanging() *messages.Refusal {
	return messages.Retryable(messages.ErrorClusterLeaderChanging, time.Second, nil,
		"the cluster database is changing its leader; nothing was written, try again").Wrapping(errors.New("driver: bad connection"))
}
