//go:build linux && dqlite

package materials

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"slices"
	"time"

	"gpuworks.ai/gpuworks/internal/server/clustergeneration"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
)

// InspectRequiredMaterialsAt scans the data directory using served as the
// canonical replica root.
func InspectRequiredMaterialsAt(ctx context.Context, dataDir, served string, st materialmodel.Repo) (MaterialInventory, error) {
	return inspectRequiredMaterials(ctx, dataDir, served, st)
}

// Receiver state helpers.
func (r *Receiver) SetHolders(h *Holders)       { r.holders = h }
func (r *Receiver) SyncDir() func(string) error { return r.syncDir }
func (r *Receiver) ReceiveReceipt(ctx context.Context, digest string, source io.Reader) (MaterialReceipt, error) {
	return r.receive(ctx, digest, source)
}
func NewRawReceiver(root string, memberID uint64) *Receiver {
	return &Receiver{root: root, memberID: memberID}
}

// Eligibility state inspection and control helpers.
func (e *Eligibility) Deadline() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.deadline
}
func (e *Eligibility) SetDeadline(d time.Time) {
	e.mu.Lock()
	e.deadline = d
	e.mu.Unlock()
}
func (e *Eligibility) Epoch() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.epoch
}
func (e *Eligibility) SetEpoch(epoch uint64) {
	e.mu.Lock()
	e.epoch = epoch
	e.mu.Unlock()
}
func (e *Eligibility) ProvedAt() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.provedAt
}
func (e *Eligibility) SetProvedAt(t time.Time) {
	e.mu.Lock()
	e.provedAt = t
	e.mu.Unlock()
}
func (e *Eligibility) IsRunning() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.running
}
func (e *Eligibility) SetRunning(running bool) {
	e.mu.Lock()
	e.running = running
	e.mu.Unlock()
}
func (e *Eligibility) Interval() time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.interval
}
func (e *Eligibility) SetInterval(d time.Duration) {
	e.mu.Lock()
	e.interval = d
	e.mu.Unlock()
}
func (e *Eligibility) IdleRest() time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.idleRest
}
func (e *Eligibility) SetNow(fn func() time.Time) {
	e.mu.Lock()
	e.now = fn
	e.mu.Unlock()
}
func (e *Eligibility) Now() time.Time {
	e.mu.Lock()
	fn := e.now
	e.mu.Unlock()
	return fn()
}
func (e *Eligibility) Prove() func(context.Context) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.prove
}
func (e *Eligibility) SetProve(fn func(context.Context) (bool, error)) {
	e.mu.Lock()
	e.prove = fn
	e.mu.Unlock()
}
func (e *Eligibility) RunCtx() context.Context {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.runCtx
}
func (e *Eligibility) SetRunCtx(ctx context.Context) {
	e.mu.Lock()
	e.runCtx = ctx
	e.mu.Unlock()
}
func (e *Eligibility) CancelProof() {
	e.mu.Lock()
	cancel := e.cancel
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}
func (e *Eligibility) ProofPending() bool {
	e.mu.Lock()
	ok := e.proofCtx != nil && e.proofCtx.Err() == nil
	e.mu.Unlock()
	return ok && len(e.proofSlot) == 0
}
func (e *Eligibility) ProofCtx() context.Context {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.proofCtx
}
func (e *Eligibility) ProofSlotLen() int { return len(e.proofSlot) }
func NewEligibilityRefusal(refusal string, superseded *clustergeneration.SupersededError) *Eligibility {
	return &Eligibility{refusal: refusal, superseded: superseded}
}

// Holders state helpers.
type ManifestDigests = materialManifestDigests

func (d ManifestDigests) Entries() []string { return d.entries }
func (d ManifestDigests) Secrets() []string { return d.secrets }

func (h *Holders) Open() { h.open() }
func (h *Holders) CleanedUp(pointers []materialmodel.MaterialManifestRecord, now time.Time) {
	h.cleanedUp(pointers, now)
}
func (h *Holders) ManifestEntries(clusterID, replicas string, pointer materialmodel.MaterialManifestRecord) ManifestDigests {
	return h.manifestEntries(clusterID, replicas, pointer)
}
func (h *Holders) RecordPushedHold(pusher, digest string, now time.Time) {
	h.recordPushedHold(pusher, digest, now)
}
func (h *Holders) HeldSince(digest string, since time.Time) bool { return h.heldSince(digest, since) }
func (h *Holders) HeldFor(caller, digest string, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.heldForLocked(caller, digest, now)
}
func (h *Holders) ClearTransitManifests() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var manifests []string
	for _, transit := range h.transit {
		manifests = append(manifests, transit.manifest)
	}
	h.transit = nil
	return manifests
}
func (h *Holders) ClearCaches() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.manifests = nil
	h.misses = nil
	h.recent = nil
}
func (h *Holders) RecentCountFor(source int64) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.recent[source])
}

// RequestTracker, PendingNotice, ReferencePendingNotice, Completion, RenewalPeers helpers.
func (t *RequestTracker) IdleChan() chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.idle
}
func (t *RequestTracker) ClosedAndActive() (bool, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed, t.active
}
func (n *ReferencePendingNotice) Since() time.Time {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.since
}
func (n *PendingNotice) SetSince(t time.Time) {
	n.mu.Lock()
	n.since = t
	n.mu.Unlock()
}
func (c *Completion) IndexedCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.indexed)
}
func (c *Completion) Gaps() *materialsync.GapTracker { return &c.gaps }
func (r *RenewalPeers) SnapshotState() ([]RenewalPeerOutcome, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.peers), r.noMajority
}

// PeerNotReceived, ScanStability, Veto, ReadRefusal, ProofFetch, LocalDigestMismatchError helpers.
func (t *PeerNotReceived) PruneMembers(active []materialmodel.ClusterTransportMember) {
	t.pruneMembers(active)
}
func (t *PeerNotReceived) ObserveConfirmed(memberID uint64, digest string, log *slog.Logger) {
	t.observeConfirmed(memberID, digest, log)
}
func (s *ScanStability) ClearMismatchPath(path string) { s.clearMismatchPath(path) }
func (s *ScanStability) ClearMismatches()              { s.clearMismatches() }
func (v Veto) Result(err error) error                  { return v.result(err) }
func NewVeto(err error, cause materialmodel.AdmissionCloseCause) Veto {
	return Veto{err: err, cause: cause}
}
func (r *ReadRefusal) Reason() string { return r.reason }
func (f *ProofFetch) Unindexed() map[string]string {
	out := make(map[string]string, len(f.unindexed))
	maps.Copy(out, f.unindexed)
	return out
}
func NewLocalDigestMismatchWithErr(err error) *LocalDigestMismatchError {
	return &LocalDigestMismatchError{err: err}
}
func (e *LocalDigestMismatchError) SetErr(err error) *LocalDigestMismatchError {
	e.err = err
	return e
}
func (e *MissingError) Paths() []string { return e.paths() }
func (e *NotHeldError) Holders() int    { return e.holders }
func (e *NotHeldError) Tried() []string { return e.tried }
func (h *ProofRenewalHealth) SlowCountValue() uint64 {
	return h.slowCountValue()
}
func (f *ProofFetch) LookupRowStates(digests []string) (map[string]FetchRowState, bool) {
	return f.lookupRowStates(digests)
}
func (f *ProofFetch) IsVerified(digest string) bool { return f.verified[digest] }
func NewMaterialQuarantineLimits(maxFiles int, maxBytes int64) MaterialQuarantineLimits {
	return MaterialQuarantineLimits{maxFiles: maxFiles, maxBytes: maxBytes}
}
func NewMaterialPeerAwaitsUpgrade(err error) *MaterialPeerAwaitsUpgrade {
	return &MaterialPeerAwaitsUpgrade{err: err}
}
func (c *MaterialWantedCache) SetLeaderHook(fn func(context.Context) (uint64, bool)) {
	c.mu.Lock()
	c.leaderHook = fn
	c.mu.Unlock()
}
