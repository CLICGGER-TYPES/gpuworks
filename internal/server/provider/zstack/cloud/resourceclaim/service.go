// Package resourceclaim manages ZStack Cloud GPU ownership for inference instances.
package resourceclaim

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/provider"
	cloudstore "gpuworks.ai/gpuworks/internal/server/store/zstack/cloud"
)

// ErrNotFound is returned by NodeStore when a node or instance does not exist.
var ErrNotFound = errors.New("not found")

// NodeStateOnline is the node state required before reserving Cloud GPUs.
const NodeStateOnline = "online"

// GPU is the per-card projection needed to match a node's GPU index to Cloud inventory.
type GPU struct {
	Index   int
	PCIeBDF string
}

// Node is the node projection needed by Cloud resource leasing.
type Node struct {
	UUID       string
	State      string
	ServerURL  string
	GPUCount   int
	MemTotalKB int64
	GPUs       []GPU
}

// GPUByIndex returns the card with index, when present on the node.
func (n Node) GPUByIndex(index int) (GPU, bool) {
	for _, g := range n.GPUs {
		if g.Index == index {
			return g, true
		}
	}
	return GPU{}, false
}

// NodeStore is the narrow read-only slice of the platform store used by resourceclaim.
type NodeStore interface {
	NodeByUUID(uuid string) (Node, error)
	NodeWithGPUs(uuid string) (Node, error)
	InstanceExists(uuid string) (bool, error)
}

// Service owns Cloud resource leases and the inference-node lifecycle hooks.
type Service struct {
	// Serializes observation and confirmed writes within this application.
	resourceMu sync.Mutex
	nodes      NodeStore
	cloudStore *cloudstore.Store
	providers  *provider.Service
	now        func() time.Time
}

// New binds an application-scoped lease service to its node reader, Cloud ledger, and provider drivers.
func New(nodes NodeStore, cloudStore *cloudstore.Store, providers *provider.Service) *Service {
	return &Service{nodes: nodes, cloudStore: cloudStore, providers: providers, now: func() time.Time { return time.Now().UTC() }}
}

func (s *Service) driverCreds(providerID uint) (provider.Driver, provider.Credentials, error) {
	if s.providers == nil {
		return nil, provider.Credentials{}, fmt.Errorf("provider service is unavailable")
	}
	return s.providers.DriverCredentials(providerID)
}

func (s *Service) applyResourceMutation(ctx context.Context, providerID uint, mutation ResourceMutation) error {
	driver, creds, err := s.driverCreds(providerID)
	if err != nil {
		return err
	}
	mutator, ok := driver.(ResourceMutator)
	if !ok {
		return provider.ErrUnsupported
	}
	return mutator.ApplyResourceMutation(ctx, creds, mutation)
}

var _ provider.InferenceNodeLifecycleHandler = (*Service)(nil)
