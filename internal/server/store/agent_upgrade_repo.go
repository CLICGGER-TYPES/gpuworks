package store

import (
	"errors"
	"time"

	"gpuworks.ai/gpuworks/internal/server/agentupgrade/upgrademodel"
)

// AgentUpgradeRepo adapts *Store to upgrademodel.Store so agentupgrade never
// imports store.
type AgentUpgradeRepo struct {
	st *Store
}

// AgentUpgradeRepo returns the agent-upgrade repository backed by s.
func (s *Store) AgentUpgradeRepo() upgrademodel.Store {
	if s == nil {
		return nil
	}
	return &AgentUpgradeRepo{st: s}
}

// AgentUpgradeNode projects one store.Node onto upgrademodel.Node.
func AgentUpgradeNode(n Node) upgrademodel.Node {
	return upgrademodel.Node{
		ID:            n.ID,
		UUID:          n.UUID,
		Name:          n.Name,
		Hostname:      n.Hostname,
		AgentVersion:  n.AgentVersion,
		OS:            n.OS,
		Arch:          n.Arch,
		ConnectMode:   n.ConnectMode,
		KubeClusterID: n.KubeClusterID,
	}
}

// AgentUpgradeNodes projects a slice of store.Node onto []upgrademodel.Node.
func AgentUpgradeNodes(nodes []Node) []upgrademodel.Node {
	if nodes == nil {
		return nil
	}
	out := make([]upgrademodel.Node, len(nodes))
	for i, n := range nodes {
		out[i] = AgentUpgradeNode(n)
	}
	return out
}

type wrappedUpgradeErr struct{ sentinel, cause error }

func (e wrappedUpgradeErr) Error() string   { return e.cause.Error() }
func (e wrappedUpgradeErr) Unwrap() []error { return []error{e.sentinel, e.cause} }

func mapUpgradeErr(err error) error {
	switch {
	case errors.Is(err, ErrNotFound):
		return wrappedUpgradeErr{sentinel: upgrademodel.ErrNotFound, cause: err}
	case errors.Is(err, ErrAgentUpgradeConflict):
		return wrappedUpgradeErr{sentinel: upgrademodel.ErrConflict, cause: err}
	case errors.Is(err, ErrAgentUpgradeRequestChanged):
		return wrappedUpgradeErr{sentinel: upgrademodel.ErrRequestChanged, cause: err}
	default:
		return err
	}
}

// The projections are conversions, so a column added to a row and not to the
// model does not compile.
func toUpgradeRun(r AgentUpgradeRun) upgrademodel.Run { return upgrademodel.Run(r) }

func fromUpgradeRun(r upgrademodel.Run) AgentUpgradeRun { return AgentUpgradeRun(r) }

func toUpgradeItem(i AgentUpgradeItem) upgrademodel.Item { return upgrademodel.Item(i) }

func fromUpgradeItem(i upgrademodel.Item) AgentUpgradeItem { return AgentUpgradeItem(i) }

func toUpgradeItems(rows []AgentUpgradeItem) []upgrademodel.Item {
	if rows == nil {
		return nil
	}
	out := make([]upgrademodel.Item, len(rows))
	for i, row := range rows {
		out[i] = toUpgradeItem(row)
	}
	return out
}

func (r *AgentUpgradeRepo) AgentUpgradeRun(id uint) (*upgrademodel.Run, error) {
	row, err := r.st.AgentUpgradeRun(id)
	if err != nil {
		return nil, mapUpgradeErr(err)
	}
	out := toUpgradeRun(*row)
	return &out, nil
}

func (r *AgentUpgradeRepo) AgentUpgradeRuns() ([]upgrademodel.Run, error) {
	rows, err := r.st.AgentUpgradeRuns()
	if err != nil {
		return nil, err
	}
	out := make([]upgrademodel.Run, len(rows))
	for i, row := range rows {
		out[i] = toUpgradeRun(row)
	}
	return out, nil
}

func (r *AgentUpgradeRepo) AgentUpgradeItems(runID uint) ([]upgrademodel.Item, error) {
	rows, err := r.st.AgentUpgradeItems(runID)
	if err != nil {
		return nil, err
	}
	return toUpgradeItems(rows), nil
}

func (r *AgentUpgradeRepo) AgentUpgradeItem(runID uint, uuid string) (*upgrademodel.Item, error) {
	row, err := r.st.AgentUpgradeItem(runID, uuid)
	if err != nil {
		return nil, mapUpgradeErr(err)
	}
	out := toUpgradeItem(*row)
	return &out, nil
}

func (r *AgentUpgradeRepo) AgentUpgradeSlotHolders(heldSince time.Time) ([]upgrademodel.Item, error) {
	rows, err := r.st.AgentUpgradeSlotHolders(heldSince)
	if err != nil {
		return nil, err
	}
	return toUpgradeItems(rows), nil
}

func (r *AgentUpgradeRepo) CreateAgentUpgrade(run *upgrademodel.Run, items []upgrademodel.Item, now time.Time) (*upgrademodel.Run, error) {
	sr := fromUpgradeRun(*run)
	si := make([]AgentUpgradeItem, len(items))
	for i, item := range items {
		si[i] = fromUpgradeItem(item)
	}
	saved, err := r.st.CreateAgentUpgrade(&sr, si, now)
	if err != nil {
		return nil, mapUpgradeErr(err)
	}
	out := toUpgradeRun(*saved)
	return &out, nil
}

func (r *AgentUpgradeRepo) ClaimAgentUpgrade(itemID uint, session string, now, deadline time.Time, slots upgrademodel.Slots) (bool, error) {
	return r.st.ClaimAgentUpgrade(itemID, session, now, deadline, AgentUpgradeSlots(slots))
}

func (r *AgentUpgradeRepo) ClaimAgentUpgradeDrain(itemID uint, now time.Time, slots upgrademodel.Slots) (bool, error) {
	return r.st.ClaimAgentUpgradeDrain(itemID, now, AgentUpgradeSlots(slots))
}

func (r *AgentUpgradeRepo) RequeueAgentUpgradeDrain(itemID uint) (bool, error) {
	return r.st.RequeueAgentUpgradeDrain(itemID)
}

func (r *AgentUpgradeRepo) AgentUpgradeRunsWithSuccess(runIDs []uint) (map[uint]bool, error) {
	return r.st.AgentUpgradeRunsWithSuccess(runIDs)
}

func (r *AgentUpgradeRepo) UpdateAgentUpgradeItem(id uint, from []string, values map[string]any) (bool, error) {
	return r.st.UpdateAgentUpgradeItem(id, from, values)
}

func (r *AgentUpgradeRepo) PauseAgentUpgrade(id uint, reason string) error {
	return r.st.PauseAgentUpgrade(id, reason)
}

func (r *AgentUpgradeRepo) StopAgentUpgrade(id uint, now time.Time, actor string) error {
	return mapUpgradeErr(r.st.StopAgentUpgrade(id, now, actor))
}

func (r *AgentUpgradeRepo) VerifyAgentUpgrade(id uint, at time.Time, by, code, note string) (bool, error) {
	return r.st.VerifyAgentUpgrade(id, at, by, code, note)
}

func (r *AgentUpgradeRepo) RecoverAgentUpgrades(target string) error {
	return r.st.RecoverAgentUpgrades(target)
}

func (r *AgentUpgradeRepo) AgentUpgradePendingItems() ([]upgrademodel.Item, error) {
	rows, err := r.st.AgentUpgradePendingItems()
	if err != nil {
		return nil, err
	}
	return toUpgradeItems(rows), nil
}

func (r *AgentUpgradeRepo) AgentUpgradeQueuedBlocker() (*upgrademodel.Item, error) {
	row, err := r.st.AgentUpgradeQueuedBlocker()
	if err != nil || row == nil {
		return nil, err
	}
	out := toUpgradeItem(*row)
	return &out, nil
}

func (r *AgentUpgradeRepo) InterruptAgentUpgrade(id uint, reason string) error {
	return r.st.InterruptAgentUpgrade(id, reason)
}

func (r *AgentUpgradeRepo) PruneAgentUpgrades(keep int) error {
	return r.st.PruneAgentUpgrades(keep)
}

func (r *AgentUpgradeRepo) UpgradeNodes() ([]upgrademodel.Node, error) {
	rows, err := r.st.ListNodes()
	if err != nil {
		return nil, err
	}
	return AgentUpgradeNodes(rows), nil
}

func (r *AgentUpgradeRepo) NodesForAgentUpgrade() ([]upgrademodel.Node, error) {
	rows, err := r.st.NodesForAgentUpgrade()
	if err != nil {
		return nil, err
	}
	return AgentUpgradeNodes(rows), nil
}

func (r *AgentUpgradeRepo) NodeByUUID(uuid string) (*upgrademodel.Node, error) {
	row, err := r.st.NodeByUUID(uuid)
	if err != nil {
		return nil, mapUpgradeErr(err)
	}
	out := AgentUpgradeNode(*row)
	return &out, nil
}

func (r *AgentUpgradeRepo) ExistingNodeUUIDs(uuids []string) (map[string]bool, error) {
	return r.st.ExistingNodeUUIDs(uuids)
}

func (r *AgentUpgradeRepo) InstancesForNode(nodeID uint) ([]upgrademodel.Instance, error) {
	rows, err := r.st.InstancesForNode(nodeID)
	if err != nil {
		return nil, err
	}
	out := make([]upgrademodel.Instance, len(rows))
	for i, row := range rows {
		out[i] = upgrademodel.Instance{
			DeploymentID: row.DeploymentID,
			UUID:         row.UUID,
			State:        row.State,
			Headless:     row.Headless,
			APIPort:      row.APIPort,
		}
	}
	return out, nil
}

func (r *AgentUpgradeRepo) DeploymentsOnNodes(uuids []string) ([]upgrademodel.DeploymentOnNode, []uint, error) {
	pairs, unreadable, err := r.st.DeploymentsOnNodes(uuids)
	if err != nil {
		return nil, nil, err
	}
	out := make([]upgrademodel.DeploymentOnNode, len(pairs))
	for i, p := range pairs {
		out[i] = upgrademodel.DeploymentOnNode{DeploymentID: p.DeploymentID, NodeUUID: p.NodeUUID}
	}
	return out, unreadable, nil
}
