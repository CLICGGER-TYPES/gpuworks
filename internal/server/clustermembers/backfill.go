package clustermembers

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// DefaultBackfillRoundBudget bounds each backfill inspection and write round
// (matching store.ClusterMembershipGrantTimeout — ADR 0137 decision 19).
const DefaultBackfillRoundBudget = 5 * time.Second

// Backfiller runs on every joined member (both while closed and while open) to
// record this member's own Raft MemberID on its unrevoked admission row when
// still 0, and to emit once-per-round diagnostics for invalid rows, unresolved
// bindings, incomparable addresses, and stored ID mismatches (ADR 0137
// decision 19).
type Backfiller struct {
	clusterID     string
	localID       uint64
	localKey      string
	localAddr     string
	members       func(context.Context) ([]cluster.Member, error)
	admissions    func(context.Context) ([]cluster.AdmissionBindingInput, error)
	writeMemberID func(ctx context.Context, clusterID, key string, memberID uint64, configured []cluster.Member) error
	firstBudget   time.Duration
	interval      time.Duration
	log           *slog.Logger
}

// DefaultBackfillInterval is how often a member checks its own MemberID and
// logs binding diagnostics (ADR 0137 decision 19).
const DefaultBackfillInterval = 30 * time.Second

// NewBackfiller constructs a Backfiller for one cluster member.
func NewBackfiller(
	clusterID string,
	localID uint64,
	localKey string,
	localAddr string,
	members func(context.Context) ([]cluster.Member, error),
	admissions func(context.Context) ([]cluster.AdmissionBindingInput, error),
	writeMemberID func(ctx context.Context, clusterID, key string, memberID uint64, configured []cluster.Member) error,
	log *slog.Logger,
) *Backfiller {
	return &Backfiller{
		clusterID:     clusterID,
		localID:       localID,
		localKey:      localKey,
		localAddr:     localAddr,
		members:       members,
		admissions:    admissions,
		writeMemberID: writeMemberID,
		firstBudget:   DefaultBackfillRoundBudget,
		interval:      DefaultBackfillInterval,
		log:           log,
	}
}

// RunFirstRound executes the synchronous startup round bounded by
// DefaultBackfillRoundBudget. Timeout or transient failure never blocks server
// startup; the background Run loop retries every 30 seconds.
func (b *Backfiller) RunFirstRound(ctx context.Context) {
	if b == nil {
		return
	}
	budget := b.firstBudget
	if budget <= 0 {
		budget = DefaultBackfillRoundBudget
	}
	roundCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	b.RunOnce(roundCtx)
}

// Run repeats RunOnce on interval until ctx is canceled.
func (b *Backfiller) Run(ctx context.Context) {
	if b == nil {
		return
	}
	interval := b.interval
	if interval <= 0 {
		interval = DefaultBackfillInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			roundCtx, cancel := context.WithTimeout(ctx, b.firstBudget)
			b.RunOnce(roundCtx)
			cancel()
		}
	}
}

// RunOnce runs a single binding-inspection and self-backfill round.
func (b *Backfiller) RunOnce(ctx context.Context) {
	if b == nil || b.members == nil || b.admissions == nil || ctx.Err() != nil {
		return
	}
	live, err := b.members(ctx)
	if err != nil {
		return
	}
	admissions, err := b.admissions(ctx)
	if err != nil {
		return
	}
	// Backfill this member's own member_id independently of whether other
	// rows fail BindMembers, so self-backfill still repairs binding state.
	b.backfillSelf(ctx, live, admissions)
	binding, bindErr := cluster.BindMembers(live, admissions)
	var rowInvalid *cluster.AdmissionRowInvalidError
	if errors.As(bindErr, &rowInvalid) {
		if b.log != nil {
			b.log.WarnContext(ctx, "invalid cluster admission row prevented membership binding",
				"code", messages.ErrorClusterAdmissionRowInvalid,
				"key_fingerprint", rowInvalid.KeyFingerprint,
				"field", rowInvalid.Field,
				"err", rowInvalid.Err)
		}
		return
	}
	if bindErr != nil {
		return
	}
	for _, u := range binding.Unbound {
		if b.log != nil {
			b.log.WarnContext(ctx, "cluster member could not be bound to an admission",
				"code", messages.ErrorClusterMemberBindingUnresolved,
				"member_id", strconv.FormatUint(u.Member.ID, 10),
				"address", u.Member.Address,
				"reason", u.Reason,
				"admission_key", u.AdmissionKey,
				"admission_address", u.AdmissionAddress)
		}
	}
	for _, d := range binding.AddressDiffers {
		if b.log != nil {
			b.log.WarnContext(ctx, "cluster member bound by id has incomparable admission and database addresses",
				"code", messages.ErrorClusterMemberAddressDiffers,
				"member_id", strconv.FormatUint(d.MemberID, 10),
				"admission_address", d.AdmissionAddress,
				"member_address", d.MemberAddress,
				"key_fingerprint", d.KeyFingerprint)
		}
	}
}

func (b *Backfiller) backfillSelf(ctx context.Context, live []cluster.Member, admissions []cluster.AdmissionBindingInput) {
	if b.localID == 0 || b.localKey == "" || b.localAddr == "" || b.writeMemberID == nil {
		return
	}
	// Only write when live config contains our exact local ID at our own
	// info.yaml database address.
	inConfigAtLocalAddr := false
	for _, m := range live {
		if m.ID != b.localID {
			continue
		}
		if comparable, equal := cluster.CompareAddresses(m.Address, b.localAddr); comparable && equal {
			inConfigAtLocalAddr = true
		} else if m.Address == b.localAddr {
			inConfigAtLocalAddr = true
		}
		break
	}
	if !inConfigAtLocalAddr {
		return
	}
	var own *cluster.AdmissionBindingInput
	for i := range admissions {
		if admissions[i].KeyFingerprint == b.localKey {
			own = &admissions[i]
			break
		}
	}
	if own == nil || own.RevokedAt != nil {
		return
	}
	if own.MemberID != 0 {
		if own.MemberID != b.localID && b.log != nil {
			b.log.WarnContext(ctx, "stored admission member_id differs from local Raft member id",
				"code", messages.ErrorClusterMemberIDStoredMismatch,
				"stored_member_id", strconv.FormatUint(own.MemberID, 10),
				"local_member_id", strconv.FormatUint(b.localID, 10),
				"address", b.localAddr,
				"key_fingerprint", b.localKey)
		}
		return
	}
	// Pass nil for configuredMembers during self-backfill because localID IS
	// intentionally our own live configured member; uniqueness against other
	// rows is enforced by the unique partial index on member_id.
	if err := b.writeMemberID(ctx, b.clusterID, b.localKey, b.localID, nil); err != nil {
		var pe *messages.ProductError
		if errors.As(err, &pe) && pe.Code() == messages.ErrorClusterAdmissionMemberIDInUse && b.log != nil {
			b.log.WarnContext(ctx, "cannot backfill member_id because another admission already records it",
				"code", messages.ErrorClusterAdmissionMemberIDInUse,
				"reason", messages.MemberIDInUseRecorded,
				"member_id", strconv.FormatUint(b.localID, 10),
				"key_fingerprint", b.localKey)
		}
	}
}
