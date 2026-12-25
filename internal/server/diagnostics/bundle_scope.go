package diagnostics

import "context"

// SuggestedScope is the server's recommended starting selection for a new
// diagnostics collection.
type SuggestedScope struct {
	WindowSeconds       int
	DeploymentIDs       []uint
	FailedDeploymentIDs []uint
	NodeUUIDs           []string
}

// SuggestScope returns the server's recommended deployments and nodes for a
// new diagnostics collection based on the last SuggestedScopeWindow.
func (m *Manager) SuggestScope(ctx context.Context) SuggestedScope {
	empty := SuggestedScope{
		WindowSeconds:       int(SuggestedScopeWindow.Seconds()),
		DeploymentIDs:       []uint{},
		FailedDeploymentIDs: []uint{},
		NodeUUIDs:           []string{},
	}
	if m == nil || m.sources == nil {
		return empty
	}
	since := m.now().Add(-SuggestedScopeWindow)
	got, err := m.sources.SuggestScope(ctx, since, MaxBundleInstances, MaxBundleNodes)
	if err != nil {
		m.log.Warn("diagnostics scope suggestion failed", "err", err)
		return empty
	}
	if got.WindowSeconds <= 0 {
		got.WindowSeconds = int(SuggestedScopeWindow.Seconds())
	}
	if got.DeploymentIDs == nil {
		got.DeploymentIDs = []uint{}
	}
	if got.FailedDeploymentIDs == nil {
		got.FailedDeploymentIDs = []uint{}
	}
	if got.NodeUUIDs == nil {
		got.NodeUUIDs = []string{}
	}
	return got
}
