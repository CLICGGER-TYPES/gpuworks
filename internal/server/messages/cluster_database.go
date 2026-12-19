package messages

import (
	"fmt"
	"strings"
)

// Control-plane cluster product errors: what a member's own database process
// reports about itself.
const (
	// ErrorClusterDatabaseLocalWriteFailed: this member's database process
	// stopped because writing its log in {path} failed after the other members
	// had committed it; {available_bytes} of {total_bytes} were free on that
	// filesystem when the server read it (absent when it could not). The
	// service starts the member again and it catches up.
	ErrorClusterDatabaseLocalWriteFailed = "CLUSTER_DATABASE_LOCAL_WRITE_FAILED"

	// ErrorClusterDatabaseCheckpointBusy: the database leader kept refusing
	// a statement ({statement}, its first word) because a checkpoint of its
	// write-ahead log was in progress; it was sent {attempts} times over
	// {waited_ms} ms, as long as the storage tier allows, and never ran.
	// Nothing was written; the request can be sent again.
	ErrorClusterDatabaseCheckpointBusy = "CLUSTER_DATABASE_CHECKPOINT_BUSY"
	// ErrorClusterLeadershipHandedOver: member {member} led the database
	// when it stopped and handed the leadership over to {leader} before its
	// database process stopped; {duration_ms} the handover took. Logged, not
	// returned.
	ErrorClusterLeadershipHandedOver = "CLUSTER_LEADERSHIP_HANDED_OVER"
	// ErrorClusterLeadershipHandoverSkipped: member {member} had nothing to
	// hand over when it stopped, for {reason}: not_leader (another member
	// leads, {leader} when its node knew which, for instance after the
	// upgrade's lead step) or no_other_voter (a single member). Logged, not
	// returned.
	ErrorClusterLeadershipHandoverSkipped = "CLUSTER_LEADERSHIP_HANDOVER_SKIPPED"
	// ErrorClusterLeadershipNotHandedOver: member {member} led the database
	// when it stopped and did not hand the leadership over, for {reason}:
	// node_unreachable (its own database node did not answer), refused (the
	// node did not start or finish the transfer), timed_out, no_successor
	// (the node stepped down but no other member was seen leading within the
	// bound). The other members elect a leader after their election timeout.
	// Logged, not returned.
	ErrorClusterLeadershipNotHandedOver = "CLUSTER_LEADERSHIP_NOT_HANDED_OVER"
	// ErrorClusterLeadershipHandedOverAfterStall: member {member} led the
	// database while its database stalled for {stall_ms} ms (the longer of
	// its log write and its main loop's lateness), longer than its
	// {election_timeout_ms} ms election timeout, and handed the leadership
	// over to {leader}, a voting member that had not stalled that long
	// within the handover interval
	// (docs/adr/0125-storage-stalls-against-the-election-timeout.md,
	// decision 9). Logged, not returned.
	ErrorClusterLeadershipHandedOverAfterStall = "CLUSTER_LEADERSHIP_HANDED_OVER_AFTER_STALL"
	// ErrorClusterLeadershipKeptAfterStall: member {member} led the database
	// while its database stalled for {stall_ms} ms, longer than its
	// {election_timeout_ms} ms election timeout, and kept the leadership,
	// for {reason}: no_clean_member (no other voting member answered that
	// it had not stalled that long within the handover interval; {members}
	// gives each one's verdict: clean, stalled, no_answer,
	// question_unknown, not_asked), handed_over_recently (this member
	// handed over less than the interval ago; it may again in
	// {retry_after_ms} ms), node_unreachable (its database node did not
	// say who votes or who leads) or not_leader (another member, {leader},
	// leads by now). Logged, not returned.
	ErrorClusterLeadershipKeptAfterStall = "CLUSTER_LEADERSHIP_KEPT_AFTER_STALL"
	// ErrorClusterLeadershipStallHandoverRefused: member {member} led the
	// database while its database stalled for {stall_ms} ms, longer than its
	// {election_timeout_ms} ms election timeout, chose {target}, a voting
	// member with a clean record, and asked its database to hand the
	// leadership to it; the database refused or the request failed, so this
	// member kept the leadership and the next record tries again
	// (docs/adr/0125-storage-stalls-against-the-election-timeout.md,
	// decision 9). Logged, not returned.
	ErrorClusterLeadershipStallHandoverRefused = "CLUSTER_LEADERSHIP_STALL_HANDOVER_REFUSED"
	// ErrorClusterMemberStopTimedOut: cluster member shutdown timed out at
	// {step} (and optional {substep} when draining the business generation).
	// Logged when the server process exits non-zero during stop.
	ErrorClusterMemberStopTimedOut = "CLUSTER_MEMBER_STOP_TIMED_OUT"
	// ErrorClusterMemberStopFailed: cluster member shutdown failed at {step}
	// (and optional {substep}). Logged when the server process exits non-zero
	// during stop.
	ErrorClusterMemberStopFailed = "CLUSTER_MEMBER_STOP_FAILED"
)

// A member's database stalled, over the last {window_minutes} minutes, for
// longer than its storage tier {tier} allows: {threshold_ms}, its
// {election_timeout_ms} election timeout divided by 1.25, in {over_minutes}
// of them. {log_write_max_ms} and {loop_late_max_ms} are the longest log write
// and the latest main loop among those minutes
// (docs/adr/0125-storage-stalls-against-the-election-timeout.md). A notice
// only: the member keeps serving. They are named Error like every product
// code whose text the client keeps under apiError.
const (
	// ErrorClusterStallsExceedTier: {suggested_tier} covers the stalls;
	// {steps} are the tiers to go through one member at a time to reach it.
	ErrorClusterStallsExceedTier = "CLUSTER_STALLS_EXCEED_TIER"
	// ErrorClusterStallsTierRecorded: the member already records
	// {recorded_tier}, which covers the stalls, and runs it from its next
	// restart.
	ErrorClusterStallsTierRecorded = "CLUSTER_STALLS_TIER_RECORDED"
	// ErrorClusterStallsTooLongForAnyTier: no tier covers the stalls; the
	// slowest covers {limit_ms}.
	ErrorClusterStallsTooLongForAnyTier = "CLUSTER_STALLS_TOO_LONG_FOR_ANY_TIER"
)

// ClusterStalls are the parameters of a ErrorClusterStalls* code,
// durations in milliseconds. SuggestedTier and Steps belong to
// ErrorClusterStallsExceedTier, RecordedTier to
// ErrorClusterStallsTierRecorded and LimitMS to
// ErrorClusterStallsTooLongForAnyTier.
type ClusterStalls struct {
	Tier, RecordedTier, SuggestedTier string
	Steps                             []string
	ElectionTimeoutMS, ThresholdMS    int64
	LogWriteMaxMS, LoopLateMaxMS      int64
	LimitMS                           int64
	OverMinutes, WindowMinutes        int
}

// Params are the code's parameters on the wire; steps stays a list, which
// the client joins with " → " (ClusterStallsFallback does the same).
func (p ClusterStalls) Params(code string) map[string]any {
	params := map[string]any{
		"tier": p.Tier, "election_timeout_ms": p.ElectionTimeoutMS, "threshold_ms": p.ThresholdMS,
		"log_write_max_ms": p.LogWriteMaxMS, "loop_late_max_ms": p.LoopLateMaxMS,
		"over_minutes": p.OverMinutes, "window_minutes": p.WindowMinutes,
	}
	switch code {
	case ErrorClusterStallsExceedTier:
		params["suggested_tier"], params["steps"] = p.SuggestedTier, p.Steps
	case ErrorClusterStallsTierRecorded:
		params["recorded_tier"] = p.RecordedTier
	case ErrorClusterStallsTooLongForAnyTier:
		params["limit_ms"] = p.LimitMS
	}
	return params
}

// ClusterStallsFallback is the English text of a ErrorClusterStalls*
// code, the same as the client's English copy; empty for another code.
func ClusterStallsFallback(code string, p ClusterStalls) string {
	took := fmt.Sprintf("log writes up to %d ms, main loop up to %d ms late", p.LogWriteMaxMS, p.LoopLateMaxMS)
	switch code {
	case ErrorClusterStallsExceedTier:
		return fmt.Sprintf("In %d of the last %d minutes this member stalled longer than storage tier %s allows (%d ms): %s. On each member in turn, change the storage tier and restart, going through %s.",
			p.OverMinutes, p.WindowMinutes, p.Tier, p.ThresholdMS, took, strings.Join(p.Steps, " → "))
	case ErrorClusterStallsTierRecorded:
		return fmt.Sprintf("In %d of the last %d minutes this member stalled longer than storage tier %s allows (%d ms): %s. It already records %s, which covers that: restart this member.",
			p.OverMinutes, p.WindowMinutes, p.Tier, p.ThresholdMS, took, p.RecordedTier)
	case ErrorClusterStallsTooLongForAnyTier:
		return fmt.Sprintf("In %d of the last %d minutes this member stalled past %d ms, the longest more than any tier allows (%d ms): %s. Move its data directory to faster storage or a less loaded host.",
			p.OverMinutes, p.WindowMinutes, p.ThresholdMS, p.LimitMS, took)
	}
	return ""
}
