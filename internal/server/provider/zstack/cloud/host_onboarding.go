package cloud

import (
	"context"
	"encoding/json"
	"fmt"

	"gpuworks.ai/gpuworks/internal/server/provider"
	cloudstore "gpuworks.ai/gpuworks/internal/server/store/zstack/cloud"
)

func (d *Driver) prepareHostForAgent(ctx context.Context, creds provider.Credentials, hostID, nodeToken string) error {
	if d.store == nil {
		return fmt.Errorf("Cloud resource store is not configured")
	}
	resources, err := d.DiscoverResources(ctx, creds)
	if err != nil {
		return err
	}
	for _, resource := range resources {
		if resource.ExternalID != hostID {
			continue
		}
		if err := checkHostOnboarding(resource); err != nil {
			return err
		}
		nodeUUID, providerID, err := d.store.HostNodeByToken(nodeToken)
		if err != nil {
			return err
		}
		raw, err := json.Marshal(resource)
		if err != nil {
			return err
		}
		return d.store.CloudLedger().SaveCloudHostSnapshot(cloudstore.CloudHost{
			ProviderID: providerID, ExternalID: resource.ExternalID, NodeUUID: nodeUUID,
			Snapshot: string(raw), InitialCPUReserved: resource.CPU.Reserved, InitialMemoryReserved: resource.Memory.Reserved,
		})
	}
	return fmt.Errorf("Cloud host not found")
}
