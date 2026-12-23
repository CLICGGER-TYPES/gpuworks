package api

import (
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster"
)

// slurmWaiting is the DTO of an entry's waiting reason, nil when it has none
// to give: the entry has a node, is revoked, or nothing known says why.
func slurmWaiting(w slurmcluster.Waiting) *dto.SlurmWaiting {
	if w.Reason == "" {
		return nil
	}
	out := &dto.SlurmWaiting{Reason: w.Reason}
	for _, h := range w.Hosts {
		out.Hosts = append(out.Hosts, dto.SlurmReachHost{Role: h.Role, Name: h.Name, Status: h.Status, Reason: h.Reason})
	}
	return out
}

// slurmReachDTO is what a check or apply found about the server's address.
func slurmReachDTO(reach provider.SlurmReach) dto.SlurmReach {
	out := dto.SlurmReach{Hosts: make([]dto.SlurmReachHost, 0, len(reach.Hosts)), NodesUnlisted: reach.NodesUnlisted, NodesPermission: reach.NodesPermission}
	for _, h := range reach.Hosts {
		out.Hosts = append(out.Hosts, dto.SlurmReachHost{Role: h.Role, Name: h.Name, Status: h.Status, Reason: h.Reason})
	}
	return out
}
