package app

import (
	"fmt"
	"log/slog"

	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/transferwire"
)

// newPolicyHub applies machine policy and wires transfer orchestration onto h.
func newPolicyHub(st *store.Store, log *slog.Logger, raw serverconfig.PeerRelay, networks *network.Service, readPrivateHosts func() []string) (*hub.Hub, *transferwire.Adapter[*store.ImageNode], error) {
	policy, err := raw.Policy()
	if err != nil {
		_ = st.Close()
		return nil, nil, err
	}
	h := hub.New(st, log)
	if err := h.SetPeerRelayPolicy(policy); err != nil {
		_ = st.Close()
		return nil, nil, fmt.Errorf("peer relay policy: %w", err)
	}
	h.SetNetworks(networks)
	return h, transferwire.NewAdapter(transferwire.Config[*store.ImageNode]{Hub: h, Repo: st.ImageTransferRepo(), Networks: networks, Planner: planning.NewPullPlanner(st, networks), MapRow: store.ImageNodeFromTransfer, NotFoundErr: store.ErrNotFound, ReadPrivateHosts: readPrivateHosts, Logger: log}), nil
}
