// Package transferwire wires hub, store-backed persistence repos, network
// planning, and imagetransfer together without importing internal/server/store
// or polluting internal/server/imagecatalog or internal/server/app.
package transferwire

import (
	"context"
	"errors"

	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/imagetransfer"
)

// HubTransport adapts *hub.Hub to imagetransfer.Transport.
type HubTransport struct {
	*hub.Hub
}

var _ imagetransfer.Transport = HubTransport{}

func (t HubTransport) AwaitReconnecting(ctx context.Context, nodeUUID string) error {
	err := t.Hub.AwaitReconnecting(ctx, nodeUUID)
	if errors.Is(err, hub.ErrSessionsStopped) {
		return imagetransfer.ErrSessionsStopped
	}
	return err
}

func (t HubTransport) ArchiveRelayFor(sourceUUID, targetUUID, kind, transferID string, onBusy func()) imagetransfer.ArchiveRelay {
	relay := t.Hub.ObservedArchiveRelayFor(sourceUUID, targetUUID, kind, transferID, onBusy)
	if relay == nil {
		return nil
	}
	return imagetransfer.ArchiveRelay(relay)
}
