package api

import (
	"time"

	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// platformClusterEntry is one Kubernetes or Slurm entry as the external
// platforms page reads it: it is a row of its own when it was connected by
// hand, and part of its account's row when it was made from the account.
type platformClusterEntry struct {
	// Account is the account it was connected from; 0 for an entry connected
	// on its own.
	Account    uint
	ID         uint
	Kind       string
	UUID, Name string
	State      provider.EnrollmentState
}

// The kinds of cluster entry and the list API each is read from.
const (
	platformEntryKube  = "kube_clusters"
	platformEntrySlurm = "slurm_clusters"
)

// platformClusterEntries is where every cluster entry stands, each by its own
// enrollment (provider.Enrollment), read from the small entries' tables and
// the Slurm memory the entry list uses. It is the one place the platforms
// page's account rows and the overview's stalled count learn an entry's
// state.
func (a *apiHandlers) platformClusterEntries(now time.Time) ([]platformClusterEntry, error) {
	kube, err := a.d.Store.KubeClusters()
	if err != nil {
		return nil, err
	}
	out := make([]platformClusterEntry, 0, len(kube))
	for _, c := range kube {
		entry := platformClusterEntry{ID: c.ID, Kind: platformEntryKube, UUID: c.UUID, Name: c.Name, State: kubeEnrollment(c).State(now)}
		if c.ProviderID != nil {
			entry.Account = *c.ProviderID
		}
		out = append(out, entry)
	}
	slurm, err := a.d.Store.SlurmClusters()
	if err != nil {
		return nil, err
	}
	var states map[uint]provider.EnrollmentState
	if a.slurm != nil {
		states, err = a.slurm.States(a.d.Store.SlurmClusterRepo(), store.SlurmClusterModels(slurm))
		if err != nil {
			return nil, err
		}
	}
	for _, c := range slurm {
		state := states[c.ID]
		if state == "" {
			state = provider.Enrollment{CreatedAt: c.CreatedAt, Enrolled: c.SlurmClusterName != "", Revoked: c.RevokedAt != nil}.State(now)
		}
		entry := platformClusterEntry{ID: c.ID, Kind: platformEntrySlurm, UUID: c.UUID, Name: c.Name, State: state}
		if c.ProviderID != nil {
			entry.Account = *c.ProviderID
		}
		out = append(out, entry)
	}
	return out, nil
}

// entriesIn are the entries of entries whose state is set.
func entriesIn(entries []platformClusterEntry, set map[string]bool) []platformClusterEntry {
	var out []platformClusterEntry
	for _, entry := range entries {
		if set[string(entry.State)] {
			out = append(out, entry)
		}
	}
	return out
}

// entriesOfAccount are the entries an account's row stands for.
func entriesOfAccount(entries []platformClusterEntry, account uint) []platformClusterEntry {
	var out []platformClusterEntry
	for _, entry := range entries {
		if entry.Account == account {
			out = append(out, entry)
		}
	}
	return out
}
