//go:build linux && dqlite

package materials

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/materialdigest"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
)

// Completion accessors.
func (c *Completion) FullInterval() time.Duration          { return c.fullInterval() }
func (c *Completion) FetchGuard() *materialsync.FetchGuard { return &c.fetchGuard }
func (c *Completion) SetInterval(interval time.Duration)   { c.setInterval(interval) }
func (c *Completion) Last() (Wanted, bool)                 { return c.last() }
func (c *Completion) Remember(wanted Wanted)               { c.remember(wanted) }
func (c *Completion) Unindexed(keys []string) []string     { return c.unindexed(keys) }
func (c *Completion) CompleteMaterials(ctx context.Context, env CompletionIO) (CompletionResult, error) {
	return c.completeMaterials(ctx, env)
}
func (c *Completion) SweepMaterials(ctx context.Context, st materialmodel.Repo, dataDir string, wanted Wanted, now time.Time, copies *CopySweep) ([]string, error) {
	return c.sweepMaterials(ctx, st, dataDir, wanted, now, copies)
}
func (c *Completion) DeriveWanted(ctx context.Context, st materialmodel.Repo, read func(context.Context, func(materialmodel.ReadTx) error) error) (Wanted, error) {
	return c.deriveWanted(ctx, st, read)
}
func (c *Completion) ConsumerCache() *materialsync.ConsumerDigestCache { return &c.consumerCache }
func (c *Completion) WantedCache() *MaterialWantedCache                { return &c.wantedCache }
func (c *Completion) SetNow(now func() time.Time) {
	c.mu.Lock()
	c.now = now
	c.mu.Unlock()
}
func (c *Completion) ResetIndexed() {
	c.mu.Lock()
	c.indexed = nil
	c.mu.Unlock()
}
func (c *Completion) HasIndexed(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.indexed[key]
}

// Eligibility exported control and query methods.
func (e *Eligibility) AdmitsUnrecorded() bool { return e.admitsUnrecorded() }
func (e *Eligibility) EligibleForResult(minRemaining time.Duration) (bool, string, time.Duration) {
	return e.eligibleForResult(minRemaining)
}
func (e *Eligibility) RefusedAs() string        { return e.refusedAs() }
func (e *Eligibility) HadNegativeVerdict() bool { return e.hadNegativeVerdict() }
func (e *Eligibility) SetOnInvalidated(fn func(materialmodel.AdmissionCloseCause)) {
	e.setOnInvalidated(fn)
}
func (e *Eligibility) SetOnInvalidatedVerdict(fn func(materialmodel.AdmissionCloseCause, bool)) {
	e.setOnInvalidatedVerdict(fn)
}
func (e *Eligibility) SetUpgradeHold(hold UpgradeHold) { e.setUpgradeHold(hold) }
func (e *Eligibility) InvalidateWithVerdict(cause materialmodel.AdmissionCloseCause, verdict bool) {
	e.invalidateWithVerdict(cause, verdict)
}
func (e *Eligibility) SetPeerContact(contact func(context.Context) bool) { e.setPeerContact(contact) }
func (e *Eligibility) SetLeaderWatch(watch func() (cluster.NodeLeader, <-chan struct{})) {
	e.setLeaderWatch(watch)
}
func (e *Eligibility) SetProofTiming(timing ProofTiming) { e.setProofTiming(timing) }
func (e *Eligibility) SetOnOutcome(fn func(proved bool)) { e.setOnOutcome(fn) }
func (e *Eligibility) SetIdleRest(rest time.Duration)    { e.setIdleRest(rest) }
func (e *Eligibility) SuccessRest() time.Duration        { return e.successRest() }
func (e *Eligibility) WaitForActiveProof(ctx context.Context, maxWait time.Duration) error {
	return e.waitForActiveProof(ctx, maxWait)
}

// Receiver exported accessors and mutators.
func (r *Receiver) Root() string                        { return r.root }
func (r *Receiver) MemberID() uint64                    { return r.memberID }
func (r *Receiver) Holders() *Holders                   { return r.holders }
func (r *Receiver) Digests() *materialdigest.Cache      { return r.digests }
func (r *Receiver) SetLog(log *slog.Logger)             { r.log = log }
func (r *Receiver) SetDigests(c *materialdigest.Cache)  { r.digests = c }
func (r *Receiver) SetRepairs(h *ReplicaHealth)         { r.repairs = h }
func (r *Receiver) SetSyncDir(fn func(string) error)    { r.syncDir = fn }
func (r *Receiver) SetSyncFile(fn func(*os.File) error) { r.syncFile = fn }
func (r *Receiver) Receive(ctx context.Context, digest string, source io.Reader) (int64, error) {
	receipt, err := r.receive(ctx, digest, source)
	return receipt.Bytes, err
}

// RequestTracker exported lifecycle methods.
func (t *RequestTracker) Begin() (context.Context, bool)              { return t.begin() }
func (t *RequestTracker) End()                                        { t.end() }
func (t *RequestTracker) Wrap(next http.HandlerFunc) http.HandlerFunc { return t.wrap(next) }
func (t *RequestTracker) Reopen() error                               { return t.reopen() }
func (t *RequestTracker) CloseAdmissions()                            { t.closeAdmissions() }
func (t *RequestTracker) Wait(ctx context.Context) error              { return t.wait(ctx) }
func (t *RequestTracker) Withdraw(ctx context.Context) error          { return t.withdraw(ctx) }
func (t *RequestTracker) IsClosed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

// Holders exported query and mutator methods.
type ReadCall = materialReadCall
type Published = materialPublished
type WantedCacheStats = materialWantedCacheStats

func (h *Holders) Opened() bool                       { return h.opened() }
func (h *Holders) ClosedFor(key string) *ReadRefusal  { return h.closedFor(key) }
func (h *Holders) SetInterval(interval time.Duration) { h.setInterval(interval) }

// RememberWanted takes wanted as a set derived now.
func (h *Holders) RememberWanted(wanted Wanted) {
	wanted.readAt = time.Now()
	h.rememberWanted(wanted)
}
func (h *Holders) ObserveMembers(members []materialmodel.ClusterTransportMember) {
	h.observeMembers(members)
}
func (h *Holders) Admit(r *http.Request, bundle *Bundle, st ReaderSource, now time.Time) (ReadCall, func(), *ReadRefusal) {
	return h.admit(r, bundle, st, now)
}
func (h *Holders) Servable(caller string, published Published, digests []string) *ReadRefusal {
	return h.servable(caller, published, digests)
}
func (h *Holders) PublishedOf(clusterID, replicas string, pointers []materialmodel.MaterialManifestRecord) Published {
	return h.publishedOf(clusterID, replicas, pointers)
}
func (h *Holders) TransitFrom(sender, digest string, now time.Time) bool {
	return h.transitFrom(sender, digest, now)
}
func (h *Holders) RecordTransit(sender, digest string, manifest Manifest, now time.Time) {
	h.recordTransit(sender, digest, manifest, now)
}
func (h *Holders) RecordHeld(digest string, now time.Time) { h.recordHeld(digest, now) }
func (h *Holders) AdmitPushedHold(digest string, now time.Time) bool {
	return h.admitPushedHold(digest, now)
}
func (h *Holders) CopiesKept(ctx context.Context, st PublicationSource, clusterID, replicas string) (func(digest string, now time.Time) bool, error) {
	return h.copiesKept(ctx, st, clusterID, replicas)
}
func (h *Holders) NoteRecent(pointers []materialmodel.MaterialManifestRecord) []materialmodel.MaterialManifestRecord {
	return h.noteRecent(pointers)
}
func (h *Holders) AdmitsPublishedEntry(ctx context.Context, st ReaderSource, clusterID, replicas, sender, digest string, now time.Time) (bool, error) {
	return h.admitsPublishedEntry(ctx, st, clusterID, replicas, sender, digest, now)
}
func (h *Holders) IsMember(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.members[key]
}

// ScanStability exported methods.
func (s *ScanStability) Begin() { s.begin() }
func (s *ScanStability) Judge(differing map[string]MaterialScanFacts) ([]string, []string) {
	return s.judge(differing)
}
func (s *ScanStability) RecordMismatch(path string) bool        { return s.recordMismatch(path) }
func (s *ScanStability) UnstableCount() int                     { return s.unstableCount() }
func (s *ScanStability) UnstableByClass() map[MaterialClass]int { return s.unstableByClass() }

// PeerNotReceived exported methods.
func (t *PeerNotReceived) Count() int                     { return t.count() }
func (t *PeerNotReceived) PeerPasses(memberID uint64) int { return t.peerPasses(memberID) }
func (t *PeerNotReceived) ObserveRefusal(memberID uint64, digest string, err error, log *slog.Logger) {
	t.observeRefusal(memberID, digest, err, log)
}
func (t *PeerNotReceived) SetNow(now func() time.Time) {
	t.mu.Lock()
	t.now = now
	t.mu.Unlock()
}

// ProofRenewalHealth, ReplicaHealth, PendingNotice, MaterialWantedCache, RenewalPeers exported methods.
func (h *ProofRenewalHealth) Snapshot() *dto.MemberProofRenewals { return h.snapshot() }
func (h *ReplicaHealth) Snapshot() *dto.MemberMaterialReplicas   { return h.snapshot() }
func (n *PendingNotice) Pending(now time.Time) (bool, time.Time, int) {
	return n.pending(now)
}
func (n *PendingNotice) Ended() (bool, time.Time, int) { return n.ended() }
func (c *MaterialWantedCache) Derive(ctx context.Context, tx IncrementalWantedSource, leaderID uint64, leaderLost bool) (Wanted, error) {
	return c.derive(ctx, tx, leaderID, leaderLost)
}
func (c *MaterialWantedCache) SnapshotStats() WantedCacheStats { return c.snapshotStats() }
func (r *RenewalPeers) BlockedByUpgrade() (bool, []RenewalPeerOutcome) {
	return r.blockedByUpgrade()
}
func (r *RenewalPeers) Peers() []RenewalPeerOutcome {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]RenewalPeerOutcome, len(r.peers))
	copy(out, r.peers)
	return out
}
func NewRenewalPeerOutcome(id uint64, outcome string) RenewalPeerOutcome {
	return RenewalPeerOutcome{id: id, outcome: outcome}
}
func (o RenewalPeerOutcome) ID() uint64      { return o.id }
func (o RenewalPeerOutcome) Outcome() string { return o.outcome }

// ReadRefusal helpers.
func NewReadRefusal(status int, reason string) *ReadRefusal {
	return &ReadRefusal{status: status, reason: reason}
}
func (r *ReadRefusal) Write(w http.ResponseWriter) { r.write(w) }

// ReceiverStatus accessors.
func (s *ReceiverStatus) Code() string          { return s.code }
func (s *ReceiverStatus) Status() int           { return s.status }
func (s *ReceiverStatus) Text() string          { return s.text }
func (s *ReceiverStatus) Unauthorized() bool    { return s.unauthorized }
func (s *ReceiverStatus) AwaitingUpgrade() bool { return s.awaitingUpgrade }
func NewReceiverStatusFull(status int, text, code string, unauthorized bool) *ReceiverStatus {
	return &ReceiverStatus{status: status, text: text, code: code, unauthorized: unauthorized}
}

// MemberPendingError & MemberRefusalError accessors.
func (e *MemberPendingError) Member() uint64 { return e.member }
func (e *MemberPendingError) Source() uint64 { return e.source }
func (e *MemberPendingError) Digest() string { return e.digest }
func (e *MemberRefusalError) Member() uint64 { return e.member }
func (e *MemberRefusalError) Source() uint64 { return e.source }
func (e *MemberRefusalError) Digest() string { return e.digest }
func (e *MemberRefusalError) Action() string { return e.action }

// Struct constructors for cross-package tests and wiring.
func NewMaterialScanFacts(digest string, size int64, modTime time.Time, absent bool) MaterialScanFacts {
	return MaterialScanFacts{digest: digest, size: size, modTime: modTime, absent: absent}
}
func NewCopySweep(holders *Holders, clusterID string, self uint64) *CopySweep {
	return &CopySweep{holders: holders, clusterID: clusterID, self: self}
}
func NewNotHeldError(holders int, tried []string) *NotHeldError {
	return &NotHeldError{holders: holders, tried: tried}
}
func NewPeerUnanswered(reason PeerUnansweredReason, status int) *PeerUnanswered {
	return &PeerUnanswered{reason: reason, status: status}
}
func SetProgressConnIdle(conn net.Conn, idle time.Duration) bool {
	if pc, ok := conn.(*materialProgressConn); ok {
		pc.idle = idle
		return true
	}
	return false
}

// Service exported test/observer hooks.
func (s *Service) ReferencesPendingObserved(now time.Time, pending []string) {
	s.referencesPendingObserved(now, pending)
}
func (s *Service) UnmanagedTokenizerRunsObserved(now time.Time, runs []uint) {
	s.unmanagedTokenizerRunsObserved(now, runs)
}
func (s *Service) UnstableObserved(now time.Time, unstable int) {
	s.unstableObserved(now, unstable)
}
func (s *Service) RowFaultsObserved(now time.Time, faults []MaterialRowFault) {
	s.rowFaultsObserved(now, faults)
}
func (s *Service) WantedGapsObserved(now time.Time, gaps []WantedGap) {
	s.wantedGapsObserved(now, gaps)
}
func (s *Service) ConsumerDiffersObserved(now time.Time, differs []Missing) {
	s.consumerDiffersObserved(now, differs)
}
func (s *Service) YieldWarmMaterialBatch(ctx context.Context) error {
	return s.yieldWarmMaterialBatch(ctx)
}
func (s *Service) CompletionFetchFile(comp *Completion, bundle *Bundle) func(context.Context, materialsync.Item) (string, error) {
	return s.completionFetchFile(comp, s.repo(), bundle)
}

// MissingError helpers.
func NewMissingError(files []MaterialFile) *MissingError { return &MissingError{files: files} }
func (e *MissingError) Files() []MaterialFile            { return e.files }
func (e *MissingError) Named() (string, int)             { return e.named() }

// ProofFetch exported methods.
func (f *ProofFetch) Manifest(pointer materialmodel.MaterialManifestRecord) (bool, error) {
	return f.manifest(pointer)
}
func (f *ProofFetch) Index() error { return f.index() }

// MemberWithoutOrigin constructor.
func NewMemberWithoutOrigin(member uint64) *MemberWithoutOrigin {
	return &MemberWithoutOrigin{member: member}
}

// ProofUnansweredError constructor.
func NewProofUnansweredError(peer *PeerUnanswered) *ProofUnansweredError {
	return &ProofUnansweredError{peer: peer}
}

// CandidateProofRecorder exported accessors.
func (r *CandidateProofRecorder) Failure() (CandidateProofFailureStage, error) { return r.failure() }
func (r *CandidateProofRecorder) Snapshot() CandidateProofMetrics              { return r.snapshot() }

// ProofRenewalHealth exported mutator.
func (h *ProofRenewalHealth) RecordSlow(observedAt time.Time, tier string, budget time.Duration, ready bool, metrics CandidateProofMetrics) uint64 {
	return h.recordSlow(observedAt, tier, budget, ready, metrics)
}
