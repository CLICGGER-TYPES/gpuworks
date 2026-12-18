//go:build !linux || !dqlite

package app

import (
	"context"
	"errors"
	"io"
	"time"

	"gpuworks.ai/gpuworks/internal/server/enrollment"
)

// AskClosedMember requires the cluster runtime, which this build lacks.
func AskClosedMember(context.Context, Config, string, string, string, []byte) ([]byte, error) {
	return nil, errors.New("asking a closed cluster member requires the native Linux dqlite server build")
}

// StreamClosedMember requires the cluster runtime, which this build lacks.
func StreamClosedMember(context.Context, Config, string, string, string, []byte, io.Writer) error {
	return errors.New("streaming from a closed cluster member requires the native Linux dqlite server build")
}

// ClusterUpgradeStepOnPeer requires the cluster runtime, which this build lacks.
func ClusterUpgradeStepOnPeer(context.Context, Config, string, string, string, time.Duration) (enrollment.ClusterUpgradeResponse, error) {
	return enrollment.ClusterUpgradeResponse{}, errors.New("a cluster upgrade step requires the native Linux dqlite server build")
}

// DiscoverClusterPeers requires the cluster runtime, which this build lacks.
func DiscoverClusterPeers(context.Context, Config, time.Duration) ([]ClusterPeerEndpoint, error) {
	return nil, errors.New("cluster peer discovery requires the native Linux dqlite server build")
}
