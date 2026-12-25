package hub

import (
	"errors"
	"fmt"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/pullref"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// PushUpdate sends an incremental desired-state update, or buffers it while
// the session's first full replay is still building (see pushInitialState).
func (s *Session) PushUpdate(su proto.StateUpdate) error {
	// Before the session's first full replay the agent has no baseline to
	// apply an incremental update to; buffer it so the replay lands first.
	if !s.initialPushFinished() {
		s.stateMu.Lock()
		if s.initialPushFinished() { // completed while we waited for the lock
			s.stateMu.Unlock()
		} else {
			if len(s.pendingUpdates) >= pendingUpdatesMax {
				s.stateMu.Unlock()
				return errors.New("session initial state replay still pending")
			}
			s.pendingUpdates = append(s.pendingUpdates, su)
			s.stateMu.Unlock()
			return nil
		}
	}
	return s.sendStateUpdate(su)
}

func (s *Session) sendStateUpdate(su proto.StateUpdate) error {
	if err := s.hydrateRuntimeAssetContent(su.Instances); err != nil {
		return err
	}
	s.omitCachedAssetContent(su.Instances)
	return s.send(proto.TStateUpdate, 0, su)
}

// pushInitialState sends the full desired state to a freshly connected agent.
// The agent clears its caches and reconciles against this.
//
// A connect storm builds thousands of these concurrently, each a multi-query
// read that can take seconds behind the store's pool; running it on the
// session goroutine delayed the ctrl read loop (and with it every RPC) until
// the build finished, which is what starved management RPCs at fleet scale
// (2026-10 l2-fleet regression). Callers therefore run it on its own
// goroutine; fullPushMu serializes full pushes per session so a full replay
// can never interleave with another one, and the first completion releases
// the incremental updates buffered by PushUpdate.
func (s *Session) pushInitialState() (err error) {
	s.fullPushMu.Lock()
	defer s.fullPushMu.Unlock()
	// Updates buffered from HERE on may postdate the snapshot: the reads'
	// transactions see the store as of their start, so anything committed
	// while they run can be missing from the snapshot yet already buffered.
	s.stateMu.Lock()
	baseline := len(s.pendingUpdates)
	s.stateMu.Unlock()
	defer func() {
		if err != nil {
			// No snapshot reached the agent, so nothing it would supersede:
			// keep every buffered update.
			baseline = 0
		}
		s.finishInitialPush(baseline)
	}()
	ds, clusterID, err := s.buildReplay()
	if err != nil {
		return err
	}
	if err := s.send(proto.TStateSync, 0, ds); err != nil {
		return err
	}
	// The replay is on the wire: a failure to follow it with the entry's
	// settings must not read as a failed replay (which would keep buffered
	// updates the snapshot already contains). The next connection, or the
	// next edit of the entry, sends them again.
	if s.kubeSettingsSent.CompareAndSwap(false, true) {
		if err := s.pushKubeSettings(clusterID); err != nil {
			s.kubeSettingsSent.Store(false)
			if !errors.Is(err, errSessionClosed) {
				s.hub.log.Warn("kubernetes settings push failed", "node", s.NodeUUID, "err", err)
			}
		}
	}
	return nil
}

// buildReplay reads the session's full desired state, and the Kubernetes
// cluster entry its node belongs to (0 for none), under one of the
// fleet-wide replay slots (Hub.pushLimiter), and gives the slot back before
// the caller writes it to the agent: the slots bound the store's work, and a
// peer that stops reading must not hold one through its 30 s write timeout,
// as sixteen stalled peers would otherwise hold every replay up. A session
// that dies while waiting for a slot (agents churning through a storm) gives
// up instead of spending one on a replay nobody reads.
func (s *Session) buildReplay() (proto.DesiredState, uint, error) {
	select {
	case s.hub.pushLimiter <- struct{}{}:
	case <-s.closed:
		return proto.DesiredState{}, 0, errSessionClosed
	}
	defer func() { <-s.hub.pushLimiter }()
	node, err := s.hub.store.NodeByUUID(s.NodeUUID)
	if err != nil {
		return proto.DesiredState{}, 0, err
	}
	ds, err := s.hub.store.DesiredStateForNode(node.ID)
	if err != nil {
		return proto.DesiredState{}, 0, err
	}
	if err := s.hub.planReplay(node, &ds); err != nil {
		return proto.DesiredState{}, 0, err
	}
	if err := s.completeNetworkConfig(node, &ds.Network); err != nil {
		return proto.DesiredState{}, 0, err
	}
	if ds.ReleasedDirGroups, err = s.hub.store.ReleasedManagedDirGroups(s.managedDirGroups); err != nil {
		return proto.DesiredState{}, 0, err
	}
	if err := s.hydrateRuntimeAssetContent(ds.Instances); err != nil {
		return proto.DesiredState{}, 0, err
	}
	s.omitCachedAssetContent(ds.Instances)
	return ds, node.KubeClusterID, nil
}

// errSessionClosed reports a replay abandoned because its session ended first.
var errSessionClosed = errors.New("session closed before its initial replay")

// pendingUpdatesMax bounds the incremental updates buffered while a freshly
// connected session's initial replay is still building. Past it the update is
// refused and the caller's retry path (the controller already has one)
// re-sends once the session is ready; an unbounded buffer would silently
// delay desired state behind a connect storm.
const pendingUpdatesMax = 128

// initialPushConcurrency bounds the full replays building at once fleet-wide
// (their store reads; the write to the agent happens after the slot is given
// back). Sixteen keeps the store responsive for everything else (the status
// worker above all) while a 1000-node connect storm still finishes its
// replays in seconds.
const initialPushConcurrency = 16

func (s *Session) initialPushFinished() bool {
	select {
	case <-s.initialPushDone:
		return true
	default:
		return false
	}
}

// finishInitialPush releases exactly once. The first baseline updates were
// buffered before the replay's store read, so the snapshot already contains
// them and they are dropped — replaying them would walk the agent's state
// backwards. Everything buffered after the read is newer than the snapshot
// and is flushed in submission order once the replay is on the wire.
func (s *Session) finishInitialPush(baseline int) {
	s.stateMu.Lock()
	if s.initialPushFinished() {
		s.stateMu.Unlock()
		return
	}
	close(s.initialPushDone)
	if baseline > len(s.pendingUpdates) {
		baseline = len(s.pendingUpdates)
	}
	dropped := s.pendingUpdates[:baseline]
	newer := s.pendingUpdates[baseline:]
	s.pendingUpdates = nil
	s.stateMu.Unlock()
	if len(dropped) > 0 {
		s.hub.log.Info("discarded state updates superseded by the initial replay",
			"node", s.NodeUUID, "count", len(dropped))
	}
	for _, su := range newer {
		if err := s.sendStateUpdate(su); err != nil {
			s.hub.log.Warn("flush buffered state update", "node", s.NodeUUID, "err", err)
		}
	}
}

// nodeResolver is the network resolution the hub's network service offers,
// for pull source rules and sync groups that select nodes by network.
func (h *Hub) nodeResolver() planning.NodeResolver {
	if resolver, ok := h.networks.(interface {
		Resolve([]store.Node) (netplan.Resolution, error)
	}); ok {
		return resolver.Resolve
	}
	return nil
}

// planReplay plans what a full replay sends node from the pull settings as
// they are now, selected once for the node: where each instance's image and
// each model download comes from, and the node's proxy. Settings that cannot
// be read stop the replay: an absent proxy would read as "go direct".
func (h *Hub) planReplay(node *store.Node, ds *proto.DesiredState) error {
	selection, err := planning.PullSettingsFor(h.store, h.nodeResolver(), node)
	if err != nil {
		return fmt.Errorf("read the pull settings for node %s: %w", node.UUID, err)
	}
	ds.Network = selection.Network()
	h.planReplayImages(node, planning.ImageRules(selection.Rules), ds.Instances)
	planned, refused := planning.PlanModelFileTasks(planning.URLRules(selection.Rules), node, ds.ModelFiles)
	for _, err := range refused {
		h.log.Warn("no allowed download source for model file", "node", node.UUID, "err", err)
	}
	ds.ModelFiles = planned
	return nil
}

// planReplayImages sets each instance's pull candidates for node from the
// node's image rules, so a rule changed since the instance was launched
// governs its next pull.
func (h *Hub) planReplayImages(node *store.Node, imageRules []pullref.SourceRule, instances []proto.InstanceDesiredState) {
	for i := range instances {
		spec := &instances[i]
		if spec.DesiredState == "stopped" || strings.TrimSpace(spec.Image) == "" {
			continue
		}
		if len(spec.ImageSources) == 0 {
			spec.ImageSources = h.store.ImageCopies(spec.Image, spec.ImagePullRefs)
		}
		candidates, err := planning.PullCandidatesWith(imageRules, node, spec.Image, spec.ImageSources)
		if err != nil {
			h.log.Warn("no allowed pull source for instance image", "instance", spec.UUID, "node", node.UUID, "image", spec.Image, "err", err)
			continue
		}
		spec.ImagePullCandidates = candidates
		spec.ImagePullRefs = make([]string, 0, len(candidates))
		for _, candidate := range candidates {
			spec.ImagePullRefs = append(spec.ImagePullRefs, candidate.Ref)
		}
		if len(spec.ImagePullRefs) > 0 {
			spec.ImagePullRef = spec.ImagePullRefs[0]
		}
		spec.ImagePullExplicit = false
		spec.ImagePullProxy = ""
	}
}
