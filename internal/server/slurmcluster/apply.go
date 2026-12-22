package slurmcluster

import (
	"context"
	"errors"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/provider"
)

// An entry made from a cloud account's Slurm cluster can be put in place by
// the platform: it runs the entry's setup on the cluster's manager node through
// the account's command channel (Cloud Assistant for Alibaba Cloud E-HPC),
// after giving the GPU compute nodes that lack one a gres.conf line
// (provider.SlurmManagerScript). Removing it is the same in two steps.

// The steps of taking the setup out of a cluster again, in their order.
const (
	StepUninstallAgents = "uninstall_agents"
	StepRemoveCheck     = "remove_check"
)

// commandTimeout bounds one run: describing the cluster, Cloud Assistant
// reaching the manager node, the script (provider.SlurmApplyTimeout) and
// polling for its result.
const commandTimeout = provider.SlurmApplyTimeout + 90*time.Second

// ManagerNodes runs the setup on the manager node of a cloud account's
// cluster; *provider.Service is one.
type ManagerNodes interface {
	// SlurmApplyTarget says where the setup of the account's cluster runs, or
	// answers a *provider.SlurmApplyNotApplicableError.
	SlurmApplyTarget(ctx context.Context, providerID uint, clusterID string, listingAge time.Duration) (provider.SlurmApplyTarget, error)
	// RunSlurmSetup runs one mode of the setup there and waits for it.
	RunSlurmSetup(ctx context.Context, target provider.SlurmApplyTarget, req provider.SlurmApplyRequest) (provider.SlurmApplyResult, error)
}

// Run is a command that ran on an entry's manager node.
type Run struct {
	// Entry is the entry as it was read before the command.
	Entry  Cluster
	Result provider.SlurmApplyResult
	// NextStep is the removal step to run after this one, "" for none.
	NextStep string
}

// Apply runs the setup of the entry uuid on its cluster's manager node, or
// with checkOnly the check that says what the setup would do. The setup is
// idempotent: a run again gives the compute nodes added since a gres.conf
// line. nodes is nil when the server has no provider service.
//
// It is KindNotFound when there is no such entry and KindConflict, as a
// *provider.SlurmApplyNotApplicableError, when the entry is revoked or the
// platform cannot run its setup: nothing was run then. A step the cloud or
// the manager node did not complete is KindUpstream, as provider's error for
// it. Any other error is KindInternal, the store's own for a cloud account
// deleted after the cluster was found in it included.
//
// The command ends with ctx, so with the request that asked for it. What a
// run that finished found of the server's address is what the entry says it
// waits for, and a setup that ran is a setup the entry has seen; one that
// failed or was canceled leaves what was seen before, whatever it did on the
// cluster.
func (m *Memory) Apply(ctx context.Context, st EntryStore, nodes ManagerNodes, uuid string, checkOnly bool) (Run, error) {
	c, err := st.SlurmClusterByUUID(uuid)
	if err != nil {
		return Run{}, lookup(err)
	}
	// A revoked entry takes no new nodes.
	if c.RevokedAt != nil {
		return Run{}, commandError(notApplicable(messages.SlurmApplyReasonRevoked))
	}
	target, err := targetOf(ctx, nodes, c)
	if err != nil {
		return Run{}, commandError(err)
	}
	mode := provider.SlurmModeSetup
	if checkOnly {
		mode = provider.SlurmModeCheck
	}
	res, err := m.runOnManager(ctx, nodes, c, target, provider.SlurmApplyRequest{Mode: mode, ExpectGPU: target.ExpectGPU, ServerURL: c.ServerURL})
	if err != nil {
		return Run{}, err
	}
	m.Reached(c.ID, res.Reach)
	if !checkOnly {
		m.SetupRan(c.ID)
	}
	return Run{Entry: c, Result: res}, nil
}

// Remove runs one step (Step*) of taking the setup of the entry uuid out of
// its cluster again, and says which comes next. A revoked entry can be
// removed: its scripts stay served for that. It is KindInvalid for another
// step, before the entry is read, and otherwise fails and ends as Apply does.
// The entry remembers nothing of it.
func (m *Memory) Remove(ctx context.Context, st EntryStore, nodes ManagerNodes, uuid, step string) (Run, error) {
	var mode, next string
	switch step {
	case StepUninstallAgents:
		mode, next = provider.SlurmModeUninstallAgents, StepRemoveCheck
	case StepRemoveCheck:
		mode = provider.SlurmModeRemoveCheck
	default:
		return Run{}, invalid("step", "must be uninstall_agents or remove_check")
	}
	c, err := st.SlurmClusterByUUID(uuid)
	if err != nil {
		return Run{}, lookup(err)
	}
	target, err := targetOf(ctx, nodes, c)
	if err != nil {
		return Run{}, commandError(err)
	}
	res, err := m.runOnManager(ctx, nodes, c, target, provider.SlurmApplyRequest{Mode: mode})
	if err != nil {
		return Run{}, err
	}
	return Run{Entry: c, Result: res, NextStep: next}, nil
}

// targetOf is where the setup of the entry c runs. The cloud's listing is
// read anew when the cluster has no synced node to say where it is.
func targetOf(ctx context.Context, nodes ManagerNodes, c Cluster) (provider.SlurmApplyTarget, error) {
	if reason := sourceBlocked(c, nodes != nil); reason != "" {
		return provider.SlurmApplyTarget{}, notApplicable(reason)
	}
	return nodes.SlurmApplyTarget(ctx, *c.ProviderID, c.ProviderClusterID, 0)
}

// sourceBlocked is why the platform cannot run the setup of the entry c
// whatever its cloud account says, "" when the account decides.
func sourceBlocked(c Cluster, hasProviders bool) string {
	switch {
	case c.ProviderID == nil:
		return messages.SlurmApplyReasonNoSource
	case !hasProviders:
		return messages.SlurmApplyReasonNoProvider
	}
	return ""
}

// runOnManager sends req to the manager node and waits, at most
// commandTimeout. The manager node fetches the entry's setup script by a
// one-time code instead of the entry's token, so the command the cloud keeps
// a record of holds no long-lived secret (once.go); the code is dropped when
// the run ends, spent or not.
func (m *Memory) runOnManager(ctx context.Context, nodes ManagerNodes, c Cluster, target provider.SlurmApplyTarget, req provider.SlurmApplyRequest) (provider.SlurmApplyResult, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	code, err := m.IssueSetupCode(c.ID)
	if err != nil {
		return provider.SlurmApplyResult{}, internal(err)
	}
	defer m.DiscardSetupCode(code)
	req.SetupURL = strings.TrimRight(c.ServerURL, "/") + "/slurm/setup.sh?once=" + code
	res, err := nodes.RunSlurmSetup(ctx, target, req)
	if err != nil {
		return provider.SlurmApplyResult{}, commandError(err)
	}
	return res, nil
}

func notApplicable(reason string) error {
	return &provider.SlurmApplyNotApplicableError{Reason: reason}
}

// commandError gives an error of finding the manager node or running a
// command there its Kind.
func commandError(err error) error {
	var (
		refused    *provider.SlurmApplyNotApplicableError
		permission *provider.SlurmApplyPermissionError
		failed     *provider.SlurmApplyFailedError
	)
	switch {
	case errors.As(err, &refused):
		return &kindError{kind: KindConflict, err: err}
	case errors.Is(err, provider.ErrSlurmApplyManagerUnknown), errors.As(err, &permission), errors.As(err, &failed):
		return &kindError{kind: KindUpstream, err: err}
	}
	return internal(err)
}
