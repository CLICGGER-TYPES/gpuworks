package hub

import (
	"context"
	"slices"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// ReleaseDeploymentDirs tells every connected agent that can hold managed
// directories (proto.CapManagedDirs) that the deployment is gone, so each one
// holding a group of it removes the group (ADR 0077). Which nodes hold one is
// only known to the nodes - an instance that ran there may have moved long
// ago - so the message goes to all of them; it is small and sent once per
// deleted deployment that declared directories. An agent that misses it
// (offline, the push refused) learns the same from its next connection's
// replay (proto.DesiredState.ReleasedDirGroups). It returns how many sessions
// the update was handed to. It is for callers that serve no request (the
// controller); a request's handler calls ReleaseDeploymentDirsContext.
func (h *Hub) ReleaseDeploymentDirs(deploymentID uint) int {
	return h.ReleaseDeploymentDirsContext(context.Background(), deploymentID)
}

// ReleaseDeploymentDirsContext is ReleaseDeploymentDirs for a request: each
// update changes what a node keeps, so it is marked on ctx's write ledger
// before it is handed to the session (ADR 0147 decision 3 B).
func (h *Hub) ReleaseDeploymentDirsContext(ctx context.Context, deploymentID uint) int {
	if deploymentID == 0 {
		return 0
	}
	h.mu.RLock()
	sessions := make([]*Session, 0, len(h.sessions))
	for _, session := range h.sessions {
		if slices.Contains(session.caps, proto.CapManagedDirs) {
			sessions = append(sessions, session)
		}
	}
	h.mu.RUnlock()
	sent := 0
	for _, session := range sessions {
		rpccontext.Sending(ctx, rpccontext.RPCSend)
		if err := session.PushUpdate(proto.StateUpdate{ReleasedDirDeployments: []uint{deploymentID}}); err != nil {
			h.log.Warn("could not tell the node a deployment's managed directories are released",
				"node", session.NodeUUID, "deployment", deploymentID, "err", err)
			continue
		}
		sent++
	}
	return sent
}
