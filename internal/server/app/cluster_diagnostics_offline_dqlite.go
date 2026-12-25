//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"

	"gpuworks.ai/gpuworks/internal/debuglog"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
)

// CollectClusterMemberDiagnostics builds the collection and answers its
// archive.
func CollectClusterMemberDiagnostics(ctx context.Context, in ClusterMemberDiagnosticsRequest, log *slog.Logger) (diagnostics.Bundle, string, error) {
	cfg := Config{DataDir: in.DataDir, LogFile: in.LogFile}
	members := newClusterDiagnostics(cfg)
	if members == nil {
		return diagnostics.Bundle{}, "", errors.New("the data directory is not a control-plane cluster member's")
	}
	if in.Local {
		members = localMember{members}
	}
	m := diagnostics.NewManager(filepath.Join(in.DataDir, "diagnostics"), debuglog.New(slog.DiscardHandler), diagnostics.OfflineNodes{}, diagnostics.NoRecordsScope{}, log)
	m.SetSources(diagnostics.RecordlessSources{Files: diagnostics.ServerSources{LogFile: in.LogFile, DataDir: in.DataDir}, Why: errClusterRecordsOffline})
	m.SetCluster(members)
	if in.WorkDir != "" {
		m.SetBundleDir(in.WorkDir)
	}
	return m.CollectNow(ctx, in.Request)
}

// errClusterRecordsOffline is why a member's offline collection holds no
// records.
var errClusterRecordsOffline = errors.New("the records are in the cluster database, which a collection made without the server does not open; collect them from the console while the cluster serves")

// localMember narrows a cluster to the member that collects.
type localMember struct{ diagnostics.Cluster }

func (l localMember) Members(ctx context.Context) ([]diagnostics.ClusterMember, error) {
	members, err := l.Cluster.Members(ctx)
	if err != nil {
		return nil, err
	}
	var out []diagnostics.ClusterMember
	for _, member := range members {
		if member.Self {
			out = append(out, member)
		}
	}
	if len(out) == 0 {
		// A member removed from the cluster keeps its files: its identity
		// is then no longer in the membership beside it.
		return nil, errors.New("this member is not in the membership it keeps: the id in info.yaml is not listed in cluster.yaml")
	}
	return out, nil
}
