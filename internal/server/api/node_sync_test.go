package api

import (
	"context"

	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// Tests supply only the sync operation their request is allowed to use.
type nodeSyncCallbacks struct {
	full    func(string) error
	request func(string)
	network func(string)
	kube    func(uint)
	redial  func(string)
}

func (c nodeSyncCallbacks) ResetServerDialBackoff(uuid string) {
	if c.redial == nil {
		panic("unexpected server_dial redial")
	}
	c.redial(uuid)
}

func (c nodeSyncCallbacks) RequestSync(uuid string) {
	if c.request == nil {
		panic("unexpected requested full node sync")
	}
	c.request(uuid)
}

// SyncNodeContext is the hub's: the replay is marked on the request's write
// ledger and counted before it is sent (hub's
// TestARequestsDesiredStatePushesAreMarkedBeforeTheyAreSent pins it there).
func (c nodeSyncCallbacks) SyncNodeContext(ctx context.Context, uuid string) error {
	if c.full == nil {
		panic("unexpected full node sync")
	}
	rpccontext.Sending(ctx, rpccontext.RPCSend)
	return c.full(uuid)
}

// SyncNode is the hub's push without a request: counted, on a context that
// carries no ledger, so a counting test catches a route that uses it.
func (c nodeSyncCallbacks) SyncNode(uuid string) error {
	return c.SyncNodeContext(context.Background(), uuid)
}
func (c nodeSyncCallbacks) RequestNetworkSync(uuid string) {
	if c.network == nil {
		panic("unexpected network-only node sync")
	}
	c.network(uuid)
}
func (c nodeSyncCallbacks) PushKubeSettings(clusterID uint) {
	if c.kube == nil {
		panic("unexpected Kubernetes settings push")
	}
	c.kube(clusterID)
}
