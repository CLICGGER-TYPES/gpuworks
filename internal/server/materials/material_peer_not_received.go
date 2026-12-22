//go:build linux && dqlite

package materials

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// MaterialPeerNotReceivedPasses is how many consecutive passes a peer may
// accept this source's pushed manifest and still answer with a pushed-manifest
// refusal (MATERIAL_MANIFEST_NOT_RECEIVED or a coded 403) before it is counted
// as persistently refusing and reported with a throttled warning (GWKS-1168).
const MaterialPeerNotReceivedPasses = MaterialUnstablePasses

type materialPeerNotReceivedState struct {
	passes   int
	digest   string
	since    time.Time
	reported time.Time
}

// PeerNotReceived counts, per peer, consecutive passes in which the
// peer accepted this source's pushed manifest yet still answered with a
// pushed-manifest refusal (PushedRefusal). Once a peer reaches
// MaterialPeerNotReceivedPasses it is counted and logged with a throttled
// warning; the source is never closed for it, and the peer's count clears as
// soon as it confirms a manifest again.
type PeerNotReceived struct {
	mu    sync.Mutex
	now   func() time.Time
	peers map[uint64]materialPeerNotReceivedState
}

func (t *PeerNotReceived) currentTime() time.Time {
	t.mu.Lock()
	nowFn := t.now
	t.mu.Unlock()
	if nowFn != nil {
		return nowFn().UTC()
	}
	return time.Now().UTC()
}

func (t *PeerNotReceived) recordRefusal(memberID uint64, digest string, now time.Time) (report bool, passes int, since time.Time) {
	if memberID == 0 {
		return false, 0, time.Time{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.peers == nil {
		t.peers = map[uint64]materialPeerNotReceivedState{}
	}
	st := t.peers[memberID]
	if st.passes == 0 {
		st.since = now
	}
	st.passes++
	st.digest = digest
	if st.passes >= MaterialPeerNotReceivedPasses &&
		(st.reported.IsZero() || now.Before(st.reported) || now.Sub(st.reported) >= MaterialPendingReportEvery) {
		st.reported = now
		report = true
	}
	t.peers[memberID] = st
	return report, st.passes, st.since
}

func (t *PeerNotReceived) recordConfirmed(memberID uint64) (recovered bool, passes int, since time.Time) {
	if memberID == 0 {
		return false, 0, time.Time{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.peers[memberID]
	if !ok {
		return false, 0, time.Time{}
	}
	delete(t.peers, memberID)
	return !st.reported.IsZero(), st.passes, st.since
}

func (t *PeerNotReceived) pruneMembers(active []materialmodel.ClusterTransportMember) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.peers) == 0 {
		return
	}
	present := make(map[uint64]bool, len(active))
	for _, member := range active {
		present[member.ID] = true
	}
	for id := range t.peers {
		if !present[id] {
			delete(t.peers, id)
		}
	}
}

// count answers how many peers have reached MaterialPeerNotReceivedPasses
// consecutive pushed-manifest refusals without recovering.
func (t *PeerNotReceived) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, st := range t.peers {
		if st.passes >= MaterialPeerNotReceivedPasses {
			n++
		}
	}
	return n
}

func (t *PeerNotReceived) peerPasses(memberID uint64) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.peers[memberID].passes
}

func (t *PeerNotReceived) observeRefusal(memberID uint64, digest string, err error, log *slog.Logger) {
	now := t.currentTime()
	report, passes, since := t.recordRefusal(memberID, digest, now)
	if log == nil {
		return
	}
	if report {
		log.Warn("cluster member repeatedly refused the material manifest this source pushed to it; the next pass pushes it again",
			"member", memberID,
			"digest", digest,
			"passes", passes,
			"stuck_peers", t.count(),
			"pending_for", max(now.Sub(since), 0).Round(time.Second).String(),
			"code", ManifestRefusalCode(err),
			"err", err)
		return
	}
	log.Debug("cluster member dropped what this pass pushed to it; the next pass pushes it again",
		"member", memberID,
		"digest", digest,
		"passes", passes,
		"code", ManifestRefusalCode(err),
		"err", err)
}

func (t *PeerNotReceived) observeConfirmed(memberID uint64, digest string, log *slog.Logger) {
	now := t.currentTime()
	recovered, passes, since := t.recordConfirmed(memberID)
	if recovered && log != nil {
		log.Info("cluster member confirmed the pushed material manifest again",
			"member", memberID,
			"digest", digest,
			"passes", passes,
			"was_pending_for", max(now.Sub(since), 0).Round(time.Second).String())
	}
}

type materialPeerNotReceivedKey struct{}

func WithPeerNotReceived(ctx context.Context, tracker *PeerNotReceived) context.Context {
	if tracker == nil {
		return ctx
	}
	return context.WithValue(ctx, materialPeerNotReceivedKey{}, tracker)
}

func materialPeerNotReceivedFrom(ctx context.Context) *PeerNotReceived {
	tracker, _ := ctx.Value(materialPeerNotReceivedKey{}).(*PeerNotReceived)
	return tracker
}

// RecordPushedRefusal classifies err through PushedRefusal and,
// when it turns into a pending refusal for a manifest pushed in this pass,
// updates any per-peer refusal tracker carried by ctx.
func RecordPushedRefusal(ctx context.Context, member materialmodel.ClusterTransportMember, source uint64, digest string, pushed bool, err error, log *slog.Logger) (error, bool) {
	pending, ok := PushedRefusal(member, source, digest, pushed, err)
	if !ok {
		return err, false
	}
	if tracker := materialPeerNotReceivedFrom(ctx); tracker != nil {
		tracker.observeRefusal(member.ID, digest, err, log)
	} else if log != nil {
		log.Warn("cluster member dropped what this pass pushed to it; the next pass pushes it again", "member", member.ID, "err", err)
	}
	return pending, true
}

func observeMaterialPeerConfirmed(ctx context.Context, memberID uint64, digest string, log *slog.Logger) {
	if tracker := materialPeerNotReceivedFrom(ctx); tracker != nil {
		tracker.observeConfirmed(memberID, digest, log)
	}
}

func ObservePeersConfirmedCtx(ctx context.Context, members []materialmodel.ClusterTransportMember, digest string, log *slog.Logger) {
	tracker := materialPeerNotReceivedFrom(ctx)
	if tracker == nil {
		return
	}
	for _, member := range members {
		tracker.observeConfirmed(member.ID, digest, log)
	}
}

func PrunePeerNotReceivedCtx(ctx context.Context, members []materialmodel.ClusterTransportMember) {
	if tracker := materialPeerNotReceivedFrom(ctx); tracker != nil {
		tracker.pruneMembers(members)
	}
}

func (s *Service) ObservePeersConfirmed(members []materialmodel.ClusterTransportMember, sourceID uint64, digest string) {
	s.PeerNotReceived.pruneMembers(members)
	for _, member := range members {
		if member.ID == sourceID {
			continue
		}
		s.PeerNotReceived.observeConfirmed(member.ID, digest, s.Host.Log)
	}
}

func (s *Service) ObserveProbeConfirmed(members []materialmodel.ClusterTransportMember, sourceID uint64, digest string) {
	if digest == "" {
		return
	}
	s.ObservePeersConfirmed(members, sourceID, digest)
}
