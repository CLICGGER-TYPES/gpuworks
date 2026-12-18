package accessaddress

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
)

// DesiredFor computes the Registered.AccessAddress payload for a connecting
// agent advertising CapAccessAddress.
func (c *Converger) DesiredFor(nodeUUID, dialedURL string, caps []string, status *proto.AccessAddressStatus) *proto.AccessAddress {
	if !slices.Contains(caps, proto.CapAccessAddress) {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	reported := 0
	if n := c.nodes[nodeUUID]; n != nil {
		reported = n.ReportedReverts
	}
	if status != nil && status.State == proto.AccessAddressNodeReverted && status.Reverts > reported {
		reported = status.Reverts
	}
	if c.activeURL == "" {
		return &proto.AccessAddress{
			State:           proto.AccessAddressStateUnset,
			ReportedReverts: reported,
		}
	}
	if !c.leaderReady {
		return &proto.AccessAddress{
			State:           proto.AccessAddressStatePending,
			ReportedReverts: reported,
		}
	}
	// Never instruct an https-connected node to switch to an http access address.
	if isHTTPS(dialedURL) && !isHTTPS(c.activeURL) {
		return &proto.AccessAddress{
			State:           proto.AccessAddressStatePending,
			ReportedReverts: reported,
		}
	}
	return &proto.AccessAddress{
		State:           proto.AccessAddressStateSet,
		URL:             c.activeURL,
		Pins:            slices.Clone(c.activePins),
		ReportedReverts: reported,
	}
}

// OnHello records a node's handshake facts and optional access-address status,
// updating incremental counts and emitting a deduped revert audit when needed.
func (c *Converger) OnHello(nodeID uint, nodeUUID, nodeName, connectMode, dialedURL string, kubeClusterID, slurmClusterID uint, caps []string, status *proto.AccessAddressStatus) {
	var auditRevert *proto.AccessAddressStatus
	c.mu.Lock()
	n := c.ensureNodeLocked(nodeID, nodeUUID, nodeName)
	n.ConnectMode = connectMode
	n.DialedURL = CanonicalURL(dialedURL)
	if kubeClusterID > 0 {
		n.KubeClusterID = kubeClusterID
	}
	if slurmClusterID > 0 {
		n.SlurmClusterID = slurmClusterID
	}
	n.Online = true
	n.HasCap = slices.Contains(caps, proto.CapAccessAddress)
	if !n.Known {
		n.Known = true
		c.knownCount++
	}
	if status != nil {
		auditRevert = c.applyStatusLocked(n, *status)
	}
	c.updateNodeStateLocked(n)
	needReapply := (n.KubeClusterID > 0 || n.SlurmClusterID > 0) &&
		(n.ProbeOK || (c.activeURL != "" && n.DialedURL == c.activeURL))
	c.mu.Unlock()

	if auditRevert != nil {
		c.auditRevert(nodeUUID, nodeName, *auditRevert)
	}
	if needReapply {
		c.signalReapply()
	}
}

// OnStatus records an agent's access.address.status control message.
func (c *Converger) OnStatus(nodeUUID string, status proto.AccessAddressStatus) {
	var auditRevert *proto.AccessAddressStatus
	var nodeName string
	c.mu.Lock()
	n := c.ensureNodeLocked(0, nodeUUID, "")
	nodeName = n.Name
	n.Online = true
	if !n.Known {
		n.Known = true
		c.knownCount++
	}
	auditRevert = c.applyStatusLocked(n, status)
	c.updateNodeStateLocked(n)
	needReapply := n.ProbeOK && (n.KubeClusterID > 0 || n.SlurmClusterID > 0)
	c.mu.Unlock()

	if auditRevert != nil {
		c.auditRevert(nodeUUID, nodeName, *auditRevert)
	}
	if needReapply {
		c.signalReapply()
	}
}

// OnDisconnect marks a node offline and updates its incremental state count.
func (c *Converger) OnDisconnect(nodeUUID string) {
	c.mu.Lock()
	if n, ok := c.nodes[nodeUUID]; ok {
		n.Online = false
		c.updateNodeStateLocked(n)
	}
	c.mu.Unlock()
}

// Forget removes all in-memory convergence and revert-audit state for nodeUUID.
func (c *Converger) Forget(nodeUUID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forgetLocked(nodeUUID)
}

// ForgetNodes removes all in-memory state for deleted node IDs (for
// forgetDeletedNodes in package app).
func (c *Converger) ForgetNodes(ids []uint) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range ids {
		if uuid, ok := c.nodeByID[id]; ok {
			c.forgetLocked(uuid)
		}
	}
}

func (c *Converger) forgetLocked(nodeUUID string) {
	if n, ok := c.nodes[nodeUUID]; ok {
		if n.State != "" {
			c.decCountLocked(n.State)
		}
		if n.Known {
			c.knownCount--
		}
		if n.ID != 0 {
			delete(c.nodeByID, n.ID)
		}
		delete(c.nodes, nodeUUID)
		if c.totalNodes > 0 {
			c.totalNodes--
		}
	}
	for k := range c.auditedReverts {
		if k.NodeUUID == nodeUUID {
			delete(c.auditedReverts, k)
		}
	}
}

// Snapshot returns the O(1) incremental convergence summary with up to 20
// sample nodes per state bucket.
func (c *Converger) Snapshot(_ context.Context) ConvergenceSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	total := max(c.totalNodes, len(c.nodes))
	if c.activeURL == "" {
		return ConvergenceSnapshot{Known: c.knownCount, Total: total, Buckets: []ConvergenceStateBucket{}}
	}
	samplesByState := map[string][]ConvergenceSample{}
	for _, n := range c.nodes {
		if n.State == "" {
			continue
		}
		list := samplesByState[n.State]
		if len(list) >= maxSamplesPerBucket {
			continue
		}
		samplesByState[n.State] = append(list, ConvergenceSample{
			NodeUUID: n.UUID,
			NodeName: n.Name,
			Code:     n.Code,
			Reason:   n.Reason,
			Reverts:  n.Reverts,
		})
	}
	buckets := make([]ConvergenceStateBucket, 0, len(c.counts))
	for state, count := range c.counts {
		if count <= 0 {
			continue
		}
		samples := samplesByState[state]
		sort.Slice(samples, func(i, j int) bool { return samples[i].NodeUUID < samples[j].NodeUUID })
		if samples == nil {
			samples = []ConvergenceSample{}
		}
		buckets = append(buckets, ConvergenceStateBucket{
			State:   state,
			Count:   count,
			Samples: samples,
		})
	}
	sort.Slice(buckets, func(i, j int) bool { return buckets[i].State < buckets[j].State })
	return ConvergenceSnapshot{
		Known:   c.knownCount,
		Total:   total,
		Buckets: buckets,
	}
}

// NodeStates returns a map of node UUID -> server-derived convergence state
// (empty map when no access address is active).
func (c *Converger) NodeStates() map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]string, len(c.nodes))
	if c.activeURL == "" {
		return out
	}
	for uuid, n := range c.nodes {
		if n.State != "" {
			out[uuid] = n.State
		}
	}
	return out
}

func (c *Converger) ensureNodeLocked(id uint, uuid, name string) *nodeConvergence {
	n, ok := c.nodes[uuid]
	if !ok {
		n = &nodeConvergence{ID: id, UUID: uuid, Name: name}
		c.nodes[uuid] = n
	}
	if id != 0 {
		n.ID = id
		c.nodeByID[id] = uuid
	}
	if name != "" {
		n.Name = name
	}
	return n
}

func (c *Converger) applyStatusLocked(n *nodeConvergence, status proto.AccessAddressStatus) *proto.AccessAddressStatus {
	if status.URL != "" && c.activeURL != "" && CanonicalURL(status.URL) != c.activeURL && status.State != proto.AccessAddressNodeReverted {
		return nil
	}
	n.Code = status.Code
	n.Reason = status.Reason
	if status.Reverts > 0 {
		n.Reverts = status.Reverts
	}
	if status.ProbeOK || status.State == proto.AccessAddressNodeProbeFailed || status.State == proto.AccessAddressNodeNotPersistable {
		n.ProbeOK = status.ProbeOK
		n.ProbeKnown = true
	}
	if status.State == proto.AccessAddressNodeReverted && status.Reverts > 0 {
		if status.Reverts > n.ReportedReverts {
			n.ReportedReverts = status.Reverts
		}
		key := revertAuditKey{NodeUUID: n.UUID, SwitchedAt: status.SwitchedAt, Reverts: status.Reverts}
		if _, seen := c.auditedReverts[key]; !seen {
			c.auditedReverts[key] = struct{}{}
			cp := status
			return &cp
		}
	}
	return nil
}

func (c *Converger) recomputeAllStatesLocked() {
	clear(c.counts)
	for _, n := range c.nodes {
		n.State = c.deriveNodeStateLocked(n)
		if n.State != "" {
			c.counts[n.State]++
		}
	}
}

func (c *Converger) updateNodeStateLocked(n *nodeConvergence) {
	next := c.deriveNodeStateLocked(n)
	if n.State == next {
		return
	}
	if n.State != "" {
		c.decCountLocked(n.State)
	}
	n.State = next
	if next != "" {
		c.counts[next]++
	}
}

func (c *Converger) decCountLocked(state string) {
	if c.counts[state] <= 1 {
		delete(c.counts, state)
		return
	}
	c.counts[state]--
}

func (c *Converger) deriveNodeStateLocked(n *nodeConvergence) string {
	if c.activeURL == "" {
		return ""
	}
	if n.ConnectMode == "server_dial" {
		return proto.AccessAddressNodeNotApplicable
	}
	if !n.Online {
		return proto.AccessAddressNodeOffline
	}
	if n.DialedURL == c.activeURL {
		return proto.AccessAddressNodeConverged
	}
	if isHTTPS(n.DialedURL) && !isHTTPS(c.activeURL) {
		return proto.AccessAddressNodeDowngradeRefused
	}
	if !n.HasCap {
		return proto.AccessAddressNodeAgentUpgradeNeeded
	}
	switch n.Code {
	case proto.ErrorAgentAccessAddressDowngradeRefused:
		return proto.AccessAddressNodeDowngradeRefused
	case proto.ErrorAgentAccessAddressReverted:
		return proto.AccessAddressNodeReverted
	case proto.ErrorAgentAccessAddressProbeFailed:
		return proto.AccessAddressNodeProbeFailed
	case proto.ErrorAgentAccessAddressNotPersistable:
		if n.KubeClusterID > 0 {
			return proto.AccessAddressNodeEntryReapply
		}
		return proto.AccessAddressNodeNotPersistable
	}
	return proto.AccessAddressNodeSwitching
}

func (c *Converger) auditRevert(nodeUUID, nodeName string, st proto.AccessAddressStatus) {
	if c.deps.Log == nil {
		return
	}
	c.deps.Log.Info("access_address.agent_reverted",
		"audit", true,
		"action", "access_address.agent_reverted",
		"node_uuid", nodeUUID,
		"node_name", nodeName,
		"target", st.URL,
		"previous", st.Previous,
		"reverts", st.Reverts,
		"switched_at", st.SwitchedAt,
		"reason", st.Reason,
		"code", proto.ErrorAgentAccessAddressReverted,
	)
}

func (c *Converger) signalWake() {
	select {
	case c.wakeCh <- struct{}{}:
	default:
	}
}

func (c *Converger) signalReapply() {
	select {
	case c.reapplyCh <- struct{}{}:
	default:
	}
}

func isHTTPS(raw string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "https://")
}

func entryReapplyKey(kind, uuid string) string {
	return fmt.Sprintf("%s:%s", kind, uuid)
}
