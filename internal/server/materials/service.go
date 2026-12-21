//go:build linux && dqlite

package materials

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/materialdigest"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// Host provides the narrow callbacks and dependencies that a member App supplies
// to its material replication, holder, digest-cache, and gap-reporting Service.
type Host struct {
	DataDir            string
	Log                *slog.Logger
	Repo               materialmodel.Repo
	IsGeneration       func() bool
	ReadBundle         func(allowPending bool) (*Bundle, error)
	ClusterBundle      func() (*Bundle, bool)
	Receiver           func() *Receiver
	Requests           func() *RequestTracker
	IngestMetrics      func(node string, samples []proto.MetricSample)
	ProofTiming        func() ProofTiming
	Invalidate         func(cause materialmodel.AdmissionCloseCause)
	InvalidateOutcome  func(cause materialmodel.AdmissionCloseCause, verdict bool)
	WaitForWorkerProof func(ctx context.Context, maxWait time.Duration) error
	SingleMemberClosed func() bool
	SingleMemberEpoch  func() uint64
	ReopenSingleMember func(epoch uint64)
}

// MemberPointers are a closed member's pointers to the state of its material
// service, lent read-only to business generations (ADR 0066).
type MemberPointers struct {
	Holders       *atomic.Pointer[Holders]
	Digests       *atomic.Pointer[materialdigest.Cache]
	Completion    *Completion
	Stability     *ScanStability
	Replicas      *ReplicaHealth
	ProofRenewals *ProofRenewalHealth
}

// Service owns a control-plane member's material replication, completion,
// holder-route, digest-cache, replica-health, and gap-tracking state.
type Service struct {
	Host Host

	Pending             PendingNotice
	ReferencesPending   ReferencePendingNotice
	UnmanagedTokenizers ReferencePendingNotice
	RowFaults           ReferencePendingNotice
	WantedGaps          ReferencePendingNotice
	ConsumerDiffers     ReferencePendingNotice
	Stability           ScanStability
	Unstable            ReferencePendingNotice
	PeerNotReceived     PeerNotReceived
	Completion          Completion
	Holders             atomic.Pointer[Holders]
	Digests             atomic.Pointer[materialdigest.Cache]
	Replicas            ReplicaHealth
	ProofRenewals       ProofRenewalHealth
	Lent                MemberPointers
	BatchTakenOver      atomic.Bool
}

// Pointers returns this service's own state pointers to lend to business generations.
func (s *Service) Pointers() MemberPointers {
	return MemberPointers{
		Holders:       &s.Holders,
		Digests:       &s.Digests,
		Completion:    &s.Completion,
		Stability:     &s.Stability,
		Replicas:      &s.Replicas,
		ProofRenewals: &s.ProofRenewals,
	}
}

// CurrentCompletion is the completion state this Service shares with the
// closed member that lent its material service.
func (s *Service) CurrentCompletion() *Completion {
	if s.Lent.Completion != nil {
		return s.Lent.Completion
	}
	return &s.Completion
}

// CurrentStability is the trust-root scan stability tracker this Service shares
// with the closed member that lent its material service.
func (s *Service) CurrentStability() *ScanStability {
	if s.Lent.Stability != nil {
		return s.Lent.Stability
	}
	return &s.Stability
}

// CurrentHolders is the holder-route state of the material receiver this
// Service serves: its own, or on a business generation the closed member's.
func (s *Service) CurrentHolders() *Holders {
	if lent := s.Lent.Holders; lent != nil {
		return lent.Load()
	}
	return s.Holders.Load()
}

// HoldOwnCopy marks digest as held in this member's canonical copies before it
// is written, so cleanup and holder routes honour its grace period.
func (s *Service) HoldOwnCopy(digest string) {
	if holders := s.CurrentHolders(); holders != nil {
		holders.recordHeld(digest, time.Now())
	}
}

func (s *Service) isGeneration() bool {
	return s.Host.IsGeneration != nil && s.Host.IsGeneration()
}

func (s *Service) receiver() *Receiver {
	if s.Host.Receiver == nil {
		return nil
	}
	return s.Host.Receiver()
}

func (s *Service) requests() *RequestTracker {
	if s.Host.Requests == nil {
		return nil
	}
	return s.Host.Requests()
}

func (s *Service) invalidate(cause materialmodel.AdmissionCloseCause) {
	if s.Host.Invalidate != nil {
		s.Host.Invalidate(cause)
	}
}

func (s *Service) invalidateOutcome(cause materialmodel.AdmissionCloseCause, verdict bool) {
	if s.Host.InvalidateOutcome != nil {
		s.Host.InvalidateOutcome(cause, verdict)
	}
}

func (s *Service) singleMemberClosed() bool {
	return s.Host.SingleMemberClosed != nil && s.Host.SingleMemberClosed()
}

func (s *Service) singleMemberEpoch() uint64 {
	if s.Host.SingleMemberEpoch == nil {
		return 0
	}
	return s.Host.SingleMemberEpoch()
}

func (s *Service) reopenSingleMember(epoch uint64) {
	if s.Host.ReopenSingleMember != nil {
		s.Host.ReopenSingleMember(epoch)
	}
}
