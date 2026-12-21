package app

import (
	"sync"

	"gpuworks.ai/gpuworks/internal/agent/dockerproxy"
	"gpuworks.ai/gpuworks/internal/agent/imagepull"
	"gpuworks.ai/gpuworks/internal/agent/registryprobe"
	"gpuworks.ai/gpuworks/internal/proto"
)

// nodeShared holds the process-wide configuration that multiple owners read
// and the composition root updates on state sync (ADR 0066 decision 5): the
// models root, network/proxy configuration, registry logins, and shared image
// puller/registry prober.
type nodeShared struct {
	// modelsDirMu guards modelsDir: the server can move the models root at any
	// time through a state sync, while readers (downloads, doctor, path usage)
	// run on other goroutines.
	modelsDirMu sync.RWMutex
	modelsDir   string // absolute root for downloaded models

	// netcfg is the effective network/accelerator configuration from the
	// server. The node owns it - downloads, model sync and image pulls all read
	// the same value - and the engine receives a reader for its own pulls.
	netMu  sync.RWMutex
	netcfg proto.NetworkConfig

	// registryAuth is the registry logins from the last state sync; see
	// registryLogins for why it has a type of its own.
	authMu       sync.RWMutex
	registryAuth registryLogins

	// puller pulls images from candidate sources for the engine and for the
	// image.pull RPC alike, so a registry that failed one is remembered by both.
	puller *imagepull.Puller
	// registries remembers which registries and model sites just failed on
	// this node; image pulls and model downloads try them last.
	registries *registryprobe.Prober
}

func (s *nodeShared) modelsRoot() string {
	s.modelsDirMu.RLock()
	defer s.modelsDirMu.RUnlock()
	return s.modelsDir
}

func (s *nodeShared) setModelsRoot(root string) {
	s.modelsDirMu.Lock()
	s.modelsDir = root
	s.modelsDirMu.Unlock()
}

func (s *nodeShared) setNetwork(cfg proto.NetworkConfig) {
	s.netMu.Lock()
	s.netcfg = cfg
	s.netMu.Unlock()
}

func (s *nodeShared) configuredNetwork() proto.NetworkConfig {
	s.netMu.RLock()
	defer s.netMu.RUnlock()
	return s.netcfg
}

// network is the node's network configuration as everything on the node
// applies it. With a proxy set, NoProxy is the effective list - the
// operator's, then loopback and the server's own host
// (dockerproxy.NoProxyFor) - so the agent's own requests, the CLI pulls and
// the Docker daemon's drop-in skip the same hosts.
func (s *nodeShared) network(serverURL string) proto.NetworkConfig {
	cfg := s.configuredNetwork()
	if cfg.HTTPProxy != "" || cfg.HTTPSProxy != "" {
		cfg.NoProxy = dockerproxy.NoProxyFor(cfg.NoProxy, serverURL)
	}
	return cfg
}
