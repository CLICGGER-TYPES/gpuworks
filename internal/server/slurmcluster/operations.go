package slurmcluster

import (
	"context"
	"errors"
	"slices"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster/slurmmodel"
)

// listingAge is how old the cloud's cluster listing may be when the entries'
// list consults it. The list is polled by every open page, so it must not ask
// the cloud on each poll.
const listingAge = time.Minute

// Cloud is what the views of entries ask the cloud accounts they were made
// from. It is functions, not the provider service behind them: that also runs
// commands on clusters (ManagerNodes), which reading an entry never does.
type Cloud struct {
	// Targets says where the setup of an account's clusters runs
	// (provider.Service.SlurmApplyTargets). listing is the account's cloud
	// listing, called at most once.
	Targets func(providerID uint, listing func() (provider.HPCClusterList, error)) (Targets, error)
	// Clusters is an account's cloud listing, at most maxAge old
	// (provider.Service.CachedHPCClusters). The read itself is not the
	// request's: it goes on after a request stopped waiting, once per
	// account, and a request that stops waiting gets the last listing there
	// is, or provider.ErrListingPending.
	Clusters func(ctx context.Context, providerID uint, maxAge time.Duration) (provider.HPCClusterList, error)
	// Wait bounds what one request waits for a cloud listing.
	Wait time.Duration
}

// Targets are the clusters of one cloud account; *provider.SlurmApplyTargets
// is one.
type Targets interface {
	// For is where the setup of one cluster runs, or a
	// *provider.SlurmApplyNotApplicableError.
	For(clusterID string) (provider.SlurmApplyTarget, error)
}

// Operations is whether the platform can set an entry up and take it out of
// its cluster itself (Memory.Apply, Memory.Remove). Blocked is why not
// (messages.SlurmApplyReason*), "" when nothing keeps it or the reason is not
// known. A revoked entry takes no nodes, so it is not applied, but its health
// check can still be removed.
type Operations struct {
	CanApply, CanRemove bool
	Blocked             string
}

// EntryView is an entry's View and what the cloud account it was made from
// adds to it.
type EntryView struct {
	View
	Operations
	// Account is that cloud account; zero when the entry was made by hand or
	// the accounts could not be read.
	Account slurmmodel.Account
}

// AccountStore lists the cloud accounts.
type AccountStore interface {
	CloudAccounts() ([]slurmmodel.Account, error)
}

// EntryViewStore is the store as EntryViews uses it.
type EntryViewStore interface {
	ViewStore
	AccountStore
}

// EntryViews derives the view of each entry of rows (Views) and adds its
// cloud account and the operations it allows. An account's instances are read
// once and its cloud listing is waited for at most Cloud.Wait at a time
// however many entries were made from it, so a page of entries costs the same
// whatever their number. cloud is nil when the server has no provider
// service.
func (m *Memory) EntryViews(ctx context.Context, st EntryViewStore, cloud *Cloud, rows []Cluster) (map[uint]EntryView, error) {
	out := make(map[uint]EntryView, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	accounts, done := askAccounts(ctx, cloud)
	defer done()
	views, err := m.Views(st, rows, accounts.computeNodes)
	if err != nil {
		return nil, err
	}
	sources := sourceAccounts(st, rows)
	for _, c := range rows {
		v := EntryView{View: views[c.ID], Operations: accounts.operations(c)}
		if c.ProviderID != nil {
			v.Account = sources[*c.ProviderID]
		}
		out[c.ID] = v
	}
	return out, nil
}

// sourceAccounts are the cloud accounts, by id; none is read when no entry of
// rows was made from one, and none is given when they cannot be read.
func sourceAccounts(st AccountStore, rows []Cluster) map[uint]slurmmodel.Account {
	out := map[uint]slurmmodel.Account{}
	if !slices.ContainsFunc(rows, func(c Cluster) bool { return c.ProviderID != nil }) {
		return out
	}
	list, err := st.CloudAccounts()
	if err != nil {
		return out
	}
	for _, a := range list {
		out[a.ID] = a
	}
	return out
}

// accountAnswers is what the cloud accounts answered for one listing of
// entries, each asked once.
type accountAnswers struct {
	cloud *Cloud
	ctx   context.Context
	// countCtx is the one wait for every account's compute node counts.
	countCtx context.Context
	counts   map[uint]map[string]*int
	targets  map[uint]accountTargets
	cancels  []context.CancelFunc
}

// accountTargets is one account's Targets, or why there are none.
type accountTargets struct {
	Targets
	err error
}

// askAccounts starts a listing's questions; done ends their waits.
func askAccounts(ctx context.Context, cloud *Cloud) (a *accountAnswers, done func()) {
	a = &accountAnswers{cloud: cloud, ctx: ctx, countCtx: ctx, counts: map[uint]map[string]*int{}, targets: map[uint]accountTargets{}}
	if cloud != nil {
		a.countCtx = a.wait()
	}
	return a, func() {
		for _, cancel := range a.cancels {
			cancel()
		}
	}
}

// wait is a context for one wait for the cloud, until done.
func (a *accountAnswers) wait() context.Context {
	ctx, cancel := context.WithTimeout(a.ctx, a.cloud.Wait)
	a.cancels = append(a.cancels, cancel)
	return ctx
}

// computeNodes is how many compute nodes the cloud lists for the cluster c
// was made from, nil when it does not say; an account the cloud did not
// answer for reads as unknown.
func (a *accountAnswers) computeNodes(c Cluster) *int {
	if c.ProviderID == nil || a.cloud == nil {
		return nil
	}
	byCluster, ok := a.counts[*c.ProviderID]
	if !ok {
		byCluster = map[string]*int{}
		list, err := a.cloud.Clusters(a.countCtx, *c.ProviderID, listingAge)
		if err == nil && list.Access == "" {
			for _, cl := range list.Clusters {
				byCluster[cl.ID] = cl.ComputeNodes
			}
		}
		a.counts[*c.ProviderID] = byCluster
	}
	return byCluster[c.ProviderClusterID]
}

// targetsOf are the targets of an account. Its cloud listing is waited for
// once, not once per entry.
func (a *accountAnswers) targetsOf(providerID uint) accountTargets {
	at, ok := a.targets[providerID]
	if !ok {
		ctx := a.wait()
		at.Targets, at.err = a.cloud.Targets(providerID, func() (provider.HPCClusterList, error) {
			return a.cloud.Clusters(ctx, providerID, listingAge)
		})
		a.targets[providerID] = at
	}
	return at
}

// operations is what the platform can do with the entry c.
func (a *accountAnswers) operations(c Cluster) Operations {
	if reason := sourceBlocked(c, a.cloud != nil); reason != "" {
		return Operations{Blocked: reason}
	}
	at := a.targetsOf(*c.ProviderID)
	err := at.err
	if err == nil {
		_, err = at.For(c.ProviderClusterID)
	}
	var refused *provider.SlurmApplyNotApplicableError
	switch {
	case errors.As(err, &refused):
		return Operations{Blocked: refused.Reason}
	case err != nil:
		return Operations{}
	case c.RevokedAt != nil:
		return Operations{CanRemove: true, Blocked: messages.SlurmApplyReasonRevoked}
	}
	return Operations{CanApply: true, CanRemove: true}
}
