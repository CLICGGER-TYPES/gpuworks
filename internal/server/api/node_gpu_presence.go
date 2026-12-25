package api

import "gpuworks.ai/gpuworks/internal/server/store"

func nodeHasGPU(n *store.Node) *bool {
	present := len(n.GPUs) > 0 || n.GPUCount > 0
	if present {
		return &present
	}
	// Every status.node writes the partition probe snapshot, even JSON null.
	// An untouched snapshot means no inventory report has arrived; a failed
	// empty inventory likewise cannot establish that the host has no cards.
	if n.PartitionProbes == "" || n.GPUProbeFailedAt != nil || n.GPUProbeError != "" {
		return nil
	}
	return &present
}
