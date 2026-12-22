package app

import (
	"log/slog"
	"path/filepath"

	"gpuworks.ai/gpuworks/internal/server/agentbin"
	"gpuworks.ai/gpuworks/internal/server/agentupgrade"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/version"
)

func newAgentUpgrades(st, term *store.Store, h *hub.Hub, gw agentupgrade.Gateway, dataDir string, agents agentbin.Files, clusterMember bool, log *slog.Logger) (*agentupgrade.Service, error) {
	dir := filepath.Join(dataDir, "dl")
	cfg := agentupgrade.Config{
		TargetVersion:   version.Version,
		ArtifactDir:     filepath.Join(dataDir, "agent-upgrades", "artifacts"),
		BinaryAvailable: func(name string) bool { return agents.Available(dir, name, version.Version) },
		ReadBinary:      func(name string) ([]byte, error) { return agents.ReadVerified(dir, name, version.Version) },
		Transport:       h, Gateway: gw, Logger: log, APIStore: st.AgentUpgradeRepo(),
	}
	if clusterMember {
		cfg.TermIdleWindow = agentupgrade.DefaultDrainTimeout
	}
	svc, err := agentupgrade.New(term.AgentUpgradeRepo(), cfg)
	if err != nil {
		return nil, err
	}
	h.SetAgentUpgradeObserver(svc.Observe)
	return svc, nil
}
