package clustermembers

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// ErrRevocationUndelivered is returned by ReleaseExpiredAdmission when Step 3
// did not receive transport confirmation from all live members within
// DeliveryBound.
var ErrRevocationUndelivered = errors.New("revocation delivery was not confirmed by all members within bound")

// ReleaseResult describes the outcome of Service.ReleaseExpiredAdmission.
type ReleaseResult struct {
	Skipped        bool
	Reason         string
	AlreadyRevoked bool
	InMembership   bool
	InWindow       bool
	Revoked        bool
	RemovedMember  uint64
	Undelivered    []uint64
}

// ReleaseExpiredAdmission executes the four-step release procedure of ADR 0137
// decision 19 for a single admission key:
//  1. Verify binding has no invalid rows and no unresolved members, and that
//     key is not a live database member and is past its read window (or has no
//     invitation read window, e.g. a removed seed / unfinished decision-18
//     revocation).
//  2. Revoke key through MembershipChange.Remove(0, key, false) so the key is
//     refused at transport handshakes while preserving MemberID.
//  3. Wait up to DeliveryBound for every live member to confirm the revocation.
//  4. Re-read membership; if a member bound to key entered Raft between step 1
//     and step 3 and no other unrevoked admission holds its address, remove it
//     without force.
func (s *Service) ReleaseExpiredAdmission(ctx context.Context, key string, now time.Time) (ReleaseResult, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	st, err := s.read(ctx)
	if err != nil {
		return ReleaseResult{}, err
	}
	if st.bindingErr != nil {
		return ReleaseResult{Skipped: true, Reason: "binding_error"}, st.bindingErr
	}
	if len(st.binding.Unbound) > 0 {
		// Conservative rule (ADR 0137 decision 19): when any live member is
		// unbound, release touches no key.
		return ReleaseResult{Skipped: true, Reason: "binding_unresolved"}, nil
	}
	admission, ok := st.admissionByKey(key)
	if !ok || admission.RevokedAt != nil {
		return ReleaseResult{AlreadyRevoked: true}, nil
	}
	for _, b := range st.binding.Bound {
		if b.KeyFingerprint == key {
			return ReleaseResult{InMembership: true}, nil
		}
	}
	if admission.ReadWindowEndsAt != nil && !now.After(*admission.ReadWindowEndsAt) {
		return ReleaseResult{InWindow: true}, nil
	}
	// Step 2: revoke through MembershipChange.
	if err := s.remove(ctx, 0, key, false); err != nil {
		return ReleaseResult{}, err
	}
	res := ReleaseResult{Revoked: true}
	// Step 3: wait for revocation delivery within DeliveryBound.
	if s.deliver != nil {
		bounded, cancel := context.WithTimeout(ctx, DeliveryBound)
		undelivered, deliverErr := s.deliver(bounded)
		cancel()
		undelivered = s.filterRequiredDelivery(ctx, st.members, undelivered)
		if deliverErr != nil || len(undelivered) > 0 {
			res.Undelivered = undelivered
			return res, ErrRevocationUndelivered
		}
	}
	// Step 4: re-read membership; remove a member that raced into Raft before
	// delivery completed, unless another active admission now holds its address.
	after, err := s.read(ctx)
	if err != nil {
		return res, err
	}
	if after.bindingErr != nil {
		return res, after.bindingErr
	}
	var enteredID uint64
	var enteredAddr string
	for _, r := range after.binding.Revoked {
		if r.KeyFingerprint == key {
			enteredID, enteredAddr = r.Member.ID, r.Member.Address
			break
		}
	}
	if enteredID == 0 && admission.MemberID != 0 {
		if m, ok := after.memberByID(admission.MemberID); ok {
			if _, active := after.activeBoundForMember(m.ID); !active {
				enteredID, enteredAddr = m.ID, m.Address
			}
		}
	}
	if enteredID == 0 {
		for _, m := range after.members {
			if comparable, equal := cluster.CompareAddresses(m.Address, admission.Address); comparable && equal {
				if _, active := after.activeBoundForMember(m.ID); !active {
					enteredID, enteredAddr = m.ID, m.Address
					break
				}
			}
		}
	}
	if enteredID == 0 {
		return res, nil
	}
	// Guard: never remove if another unrevoked admission now holds this address.
	for _, a := range after.admissions {
		if a.RevokedAt == nil && a.KeyFingerprint != key {
			if comparable, equal := cluster.CompareAddresses(a.Address, enteredAddr); comparable && equal {
				return res, nil
			}
		}
	}
	if enteredID == s.node.Self() {
		return res, removesSelf()
	}
	if err := s.remove(ctx, enteredID, "", false); err != nil {
		return res, err
	}
	res.RemovedMember = enteredID
	return res, nil
}

// ReleaseWorker runs on the cluster leader every 30 seconds to release expired
// non-member admissions, complete unfinished revocations, retry unconfirmed
// revocation deliveries, and remove Raft members bound to revoked admissions
// (ADR 0137 decision 19).
type ReleaseWorker struct {
	service  *Service
	interval time.Duration
	now      func() time.Time
	log      *slog.Logger

	mu              sync.Mutex
	pendingDelivery map[string]bool
}

// DefaultReleaseInterval is the leader release worker cadence (ADR 0137 decision 19).
const DefaultReleaseInterval = 30 * time.Second

// NewReleaseWorker constructs a leader-only admission release worker.
func NewReleaseWorker(service *Service, interval time.Duration, log *slog.Logger) *ReleaseWorker {
	if interval <= 0 {
		interval = DefaultReleaseInterval
	}
	return &ReleaseWorker{
		service:         service,
		interval:        interval,
		now:             func() time.Time { return time.Now().UTC() },
		log:             log,
		pendingDelivery: make(map[string]bool),
	}
}

// Forget drops all in-memory state carried from a prior leadership term.
func (w *ReleaseWorker) Forget() {
	if w == nil {
		return
	}
	w.mu.Lock()
	clear(w.pendingDelivery)
	w.mu.Unlock()
}

// Run executes an immediate pass on leadership start and then repeats every
// interval until ctx is canceled.
func (w *ReleaseWorker) Run(ctx context.Context) {
	if w == nil || w.service == nil {
		return
	}
	w.Forget()
	w.RunOnce(ctx)
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.RunOnce(ctx)
		}
	}
}

// RunOnce executes one leader release and revoked-member cleanup pass.
func (w *ReleaseWorker) RunOnce(ctx context.Context) {
	if w == nil || w.service == nil || ctx.Err() != nil {
		return
	}
	if err := w.service.requireLeader(ctx); err != nil {
		return
	}
	st, err := w.service.read(ctx)
	if err != nil || st.bindingErr != nil {
		return
	}
	// Fallback cleanup: remove any Raft member bound to a revoked admission.
	for _, rev := range st.binding.Revoked {
		if rev.Member.ID == w.service.node.Self() {
			continue
		}
		if err := w.service.remove(ctx, rev.Member.ID, "", false); err != nil && w.log != nil {
			w.log.WarnContext(ctx, "could not remove Raft member bound to revoked admission",
				"member_id", rev.Member.ID, "key_fingerprint", rev.KeyFingerprint, "err", err)
		}
	}
	if len(st.binding.Unbound) > 0 {
		return
	}
	now := w.now()
	boundKeys := make(map[string]bool, len(st.binding.Bound))
	for _, b := range st.binding.Bound {
		boundKeys[b.KeyFingerprint] = true
	}
	// Release expired non-member admissions (and removed admissions with no
	// invitation read window whose revocation was interrupted).
	for _, a := range st.admissions {
		if a.RevokedAt != nil || boundKeys[a.KeyFingerprint] {
			continue
		}
		if a.ReadWindowEndsAt != nil && !now.After(*a.ReadWindowEndsAt) {
			continue
		}
		res, err := w.service.ReleaseExpiredAdmission(ctx, a.KeyFingerprint, now)
		if errors.Is(err, ErrRevocationUndelivered) {
			w.mu.Lock()
			w.pendingDelivery[a.KeyFingerprint] = true
			w.mu.Unlock()
			if w.log != nil {
				w.log.WarnContext(ctx, "expired admission revoked; waiting for delivery confirmation",
					"key_fingerprint", a.KeyFingerprint, "undelivered", res.Undelivered)
			}
			continue
		}
		if err != nil && w.log != nil {
			w.log.WarnContext(ctx, "expired admission release failed",
				"key_fingerprint", a.KeyFingerprint, "err", err)
		}
	}
	// Re-check pending deliveries from earlier rounds in this term.
	w.mu.Lock()
	keys := make([]string, 0, len(w.pendingDelivery))
	for k := range w.pendingDelivery {
		keys = append(keys, k)
	}
	w.mu.Unlock()
	if len(keys) > 0 && w.service.deliver != nil {
		bounded, cancel := context.WithTimeout(ctx, DeliveryBound)
		undelivered, deliverErr := w.service.deliver(bounded)
		cancel()
		undelivered = w.service.filterRequiredDelivery(ctx, st.members, undelivered)
		if deliverErr == nil && len(undelivered) == 0 {
			w.mu.Lock()
			for _, k := range keys {
				delete(w.pendingDelivery, k)
			}
			w.mu.Unlock()
		}
	}
}

// filterRequiredDelivery restricts undelivered member IDs to the ADR 0137
// decision 19 required set: the current leader (if known) plus every live
// voting member that answers database probes. Permanently dead voters and
// non-voting spares do not block expired-admission release.
func (s *Service) filterRequiredDelivery(ctx context.Context, members []cluster.Member, undelivered []uint64) []uint64 {
	if len(undelivered) == 0 {
		return nil
	}
	if ctx.Err() != nil {
		return undelivered
	}
	required := make(map[uint64]bool, len(members))
	if leader, err := s.node.Leader(ctx); err == nil && leader.ID != 0 {
		required[leader.ID] = true
	}
	for _, m := range members {
		if m.Role == "voter" && Answers(ctx, s.node, m) {
			required[m.ID] = true
		}
	}
	out := make([]uint64, 0, len(undelivered))
	for _, id := range undelivered {
		if required[id] {
			out = append(out, id)
		}
	}
	return out
}

// ReleaseExpiredAtAddress checks whether an expired non-member unrevoked
// admission holds address and, if so, runs ReleaseExpiredAdmission on it so a
// new invitation can claim that address (ADR 0137 decision 19).
func (s *Service) ReleaseExpiredAtAddress(ctx context.Context, address string, now time.Time) (ReleaseResult, error) {
	if s == nil {
		return ReleaseResult{}, nil
	}
	st, err := s.read(ctx)
	if err != nil {
		return ReleaseResult{}, err
	}
	if st.bindingErr != nil {
		return ReleaseResult{Skipped: true, Reason: "binding_error"}, st.bindingErr
	}
	if len(st.binding.Unbound) > 0 {
		return ReleaseResult{Skipped: true, Reason: "binding_unresolved"}, nil
	}
	for _, a := range st.admissions {
		if a.RevokedAt != nil {
			continue
		}
		comparable, equal := cluster.CompareAddresses(a.Address, address)
		if !comparable || !equal {
			continue
		}
		if slices.ContainsFunc(st.binding.Bound, func(b cluster.BoundMember) bool { return b.KeyFingerprint == a.KeyFingerprint }) {
			return ReleaseResult{InMembership: true}, nil
		}
		if a.ReadWindowEndsAt != nil && !now.After(*a.ReadWindowEndsAt) {
			return ReleaseResult{InWindow: true}, nil
		}
		return s.ReleaseExpiredAdmission(ctx, a.KeyFingerprint, now)
	}
	return ReleaseResult{}, nil
}
