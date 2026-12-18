package accessaddress

import (
	"context"
	"sort"

	"gpuworks.ai/gpuworks/internal/proto"
)

// Entries computes the dynamic, unpersisted Kubernetes and Slurm entry status
// list for GET /api/v1/access-address and PUT /api/v1/access-address
// (ADR 0153 decision 9).
func (c *Converger) Entries(_ context.Context) []EntryStatus {
	if c.deps.ListEntries == nil {
		return []EntryStatus{}
	}
	entries, err := c.deps.ListEntries()
	if err != nil {
		return []EntryStatus{}
	}

	c.mu.Lock()
	activeURL := c.activeURL
	reapplies := make(map[string]entryReapplyRecord, len(c.entryReapplies))
	for k, v := range c.entryReapplies {
		reapplies[k] = v
	}
	// Snapshot nodes by cluster entry.
	kubeNodes := map[uint][]*nodeConvergence{}
	slurmNodes := map[uint][]*nodeConvergence{}
	for _, n := range c.nodes {
		if n.KubeClusterID > 0 {
			cp := *n
			kubeNodes[n.KubeClusterID] = append(kubeNodes[n.KubeClusterID], &cp)
		}
		if n.SlurmClusterID > 0 {
			cp := *n
			slurmNodes[n.SlurmClusterID] = append(slurmNodes[n.SlurmClusterID], &cp)
		}
	}
	c.mu.Unlock()

	out := make([]EntryStatus, 0, len(entries))
	for _, e := range entries {
		if e.Revoked {
			continue
		}
		entryURL := proto.NormalizeServerURL(e.ServerURL)
		st := EntryStatus{
			Kind:      e.Kind,
			UUID:      e.UUID,
			Name:      e.Name,
			ServerURL: entryURL,
			Managed:   e.Managed,
		}
		if activeURL != "" && isHTTPS(entryURL) && !isHTTPS(activeURL) {
			st.Status = "downgrade_refused"
			out = append(out, st)
			continue
		}

		var members []*nodeConvergence
		if e.Kind == "kubernetes" {
			members = kubeNodes[e.ID]
		} else if e.Kind == "slurm" {
			members = slurmNodes[e.ID]
		}

		needsApply, failedNodes := entryProbeEvaluation(e.Kind, entryURL, members)
		st.NeedsApply = needsApply
		st.FailedNodes = failedNodes

		key := entryReapplyKey(e.Kind, e.UUID)
		rec, hasRec := reapplies[key]

		switch {
		case len(failedNodes) > 0:
			st.Status = "failed"
			st.Code = proto.ErrorAgentAccessAddressProbeFailed
		case hasRec && rec.ServerURL == entryURL && rec.Err != "":
			st.Status = "failed"
		case e.Kind == "slurm" && !e.Managed:
			if activeURL != "" && entryURL == activeURL {
				st.Status = "manual_notice"
				st.Command = e.ApplyCommand
			} else {
				st.Status = "converged"
			}
		case needsApply:
			if e.Managed {
				st.Status = "pending"
			} else {
				st.Status = "reapply_needed"
				st.Command = e.ApplyCommand
			}
		default:
			st.Status = "converged"
		}
		out = append(out, st)
	}
	return out
}

// reapplyManagedEntries runs cloud-account managed Kubernetes and Slurm
// reapplications serially when all online nodes of an entry have reported
// ProbeOK == true (or the entry has zero online nodes), skipping any entry
// with a probe failure and auditing every result (ADR 0153 decision 9).
func (c *Converger) reapplyManagedEntries(ctx context.Context) {
	if c.deps.ListEntries == nil || c.deps.ReapplyEntry == nil {
		return
	}
	c.mu.Lock()
	activeURL := c.activeURL
	ready := c.leaderReady
	c.mu.Unlock()
	if !ready || activeURL == "" {
		return
	}

	entries, err := c.deps.ListEntries()
	if err != nil {
		return
	}

	for _, e := range entries {
		if ctx.Err() != nil {
			return
		}
		if e.Revoked || !e.Managed {
			continue
		}
		entryURL := proto.NormalizeServerURL(e.ServerURL)
		if entryURL != activeURL {
			// Skip entries that stayed on https when saving an http address.
			continue
		}

		key := entryReapplyKey(e.Kind, e.UUID)
		c.mu.Lock()
		prev := c.entryReapplies[key]
		if prev.ServerURL == entryURL && prev.Done {
			c.mu.Unlock()
			continue
		}
		var members []*nodeConvergence
		for _, n := range c.nodes {
			if (e.Kind == "kubernetes" && n.KubeClusterID == e.ID) || (e.Kind == "slurm" && n.SlurmClusterID == e.ID) {
				cp := *n
				members = append(members, &cp)
			}
		}
		c.mu.Unlock()

		needsApply, readyToApply, failedNodes := managedEntryGate(e.Kind, entryURL, members)
		if !needsApply && e.Kind == "kubernetes" && len(members) > 0 {
			// Already converged on all online nodes.
			continue
		}
		if len(failedNodes) > 0 || !readyToApply {
			continue
		}

		err := c.deps.ReapplyEntry(ctx, e)
		c.mu.Lock()
		rec := entryReapplyRecord{ServerURL: entryURL, Done: err == nil}
		if err != nil {
			rec.Err = err.Error()
		}
		c.entryReapplies[key] = rec
		c.mu.Unlock()

		if c.deps.Log != nil {
			if err != nil {
				c.deps.Log.Warn("access_address.entry_reapply_failed",
					"audit", true,
					"action", "access_address.entry_reapply_failed",
					"kind", e.Kind,
					"entry_uuid", e.UUID,
					"entry_name", e.Name,
					"server_url", entryURL,
					"err", err,
				)
			} else {
				c.deps.Log.Info("access_address.entry_reapplied",
					"audit", true,
					"action", "access_address.entry_reapplied",
					"kind", e.Kind,
					"entry_uuid", e.UUID,
					"entry_name", e.Name,
					"server_url", entryURL,
				)
			}
		}
	}
}

func entryProbeEvaluation(kind, entryURL string, members []*nodeConvergence) (needsApply bool, failedNodes []string) {
	for _, n := range members {
		if !n.Online {
			continue
		}
		if n.DialedURL != entryURL {
			needsApply = true
		}
		if n.ProbeKnown && !n.ProbeOK {
			label := n.Name
			if label == "" {
				label = n.UUID
			}
			failedNodes = append(failedNodes, label)
		}
	}
	sort.Strings(failedNodes)
	if kind == "slurm" && len(members) == 0 {
		// Slurm entries with no online nodes still need setup on managed accounts.
		return false, failedNodes
	}
	return needsApply, failedNodes
}

func managedEntryGate(kind, entryURL string, members []*nodeConvergence) (needsApply bool, readyToApply bool, failedNodes []string) {
	online := 0
	allProbeOK := true
	for _, n := range members {
		if !n.Online {
			continue
		}
		online++
		if n.DialedURL != entryURL {
			needsApply = true
		}
		if n.ProbeKnown && !n.ProbeOK {
			label := n.Name
			if label == "" {
				label = n.UUID
			}
			failedNodes = append(failedNodes, label)
			allProbeOK = false
			continue
		}
		if n.DialedURL != entryURL && !n.ProbeOK {
			allProbeOK = false
		}
	}
	sort.Strings(failedNodes)
	if online == 0 {
		// Zero online nodes: safe to reapply immediately.
		return true, true, nil
	}
	if kind == "slurm" {
		return true, allProbeOK && len(failedNodes) == 0, failedNodes
	}
	return needsApply, needsApply && allProbeOK && len(failedNodes) == 0, failedNodes
}
