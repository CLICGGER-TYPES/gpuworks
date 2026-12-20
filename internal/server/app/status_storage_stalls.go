//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// statusStalls is what one member answered the storage stall question
// (docs/adr/0125-storage-stalls-against-the-election-timeout.md). unknown
// says why there is no answer: no listener to ask, no answer, or a program
// that predates the question; it is empty when the member answered.
type statusStalls struct {
	warning *enrollment.ClusterStorageStalls
	unknown string
}

// statusStallsAsk asks one member's enrollment listener; tests replace it.
var statusStallsAsk = askStorageStalls

func askStorageStalls(ctx context.Context, s clusterStatus, origin, key string, timeout time.Duration) statusStalls {
	if !enrollment.CanonicalEnrollmentOrigin(origin) || len(s.cert) == 0 || len(s.key) == 0 {
		return statusStalls{unknown: "not asked"}
	}
	client, err := enrollment.NewClient(origin+enrollmentCertificatePath, s.clusterID, s.pin, s.protocol)
	if err != nil {
		return statusStalls{unknown: "not asked"}
	}
	defer client.Close()
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	warning, err := client.ClusterStorageStalls(callCtx, s.cert, s.key, key)
	switch {
	case errors.Is(err, enrollment.ErrStorageStallsQuestionUnknown):
		return statusStalls{unknown: "its program does not know the question"}
	case err != nil:
		return statusStalls{unknown: "no answer"}
	}
	return statusStalls{warning: warning}
}

// observeStorageStalls asks every member, this one included, for its
// storage stall warning, one after the other. A peer is asked on the
// enrollment listener the leader reported for it, bound to its member key.
func (s *clusterStatus) observeStorageStalls(ctx context.Context, timeout time.Duration) {
	origin := s.publicURL
	if origin == "" && s.enrollmentListen != "" {
		origin = "https://" + s.enrollmentListen
	}
	own, err := statusMemberKeyFingerprint(s.cert, s.key)
	if err != nil {
		own = ""
	}
	s.stalls = statusStallsAsk(ctx, *s, origin, own, timeout)
	for i := range s.peers {
		if ctx.Err() != nil {
			s.peers[i].stalls = statusStalls{unknown: "not asked"}
			continue
		}
		if s.peers[i].origin == "" {
			s.peers[i].stalls = statusStalls{unknown: "not asked"}
			continue
		}
		// A member whose database port does not answer has no database
		// process measuring, and asking it would only wait out the timeout.
		if db := s.peers[i].database; db != "" && db != "open" {
			s.peers[i].stalls = statusStalls{unknown: "not asked: its database is " + db}
			continue
		}
		s.peers[i].stalls = statusStallsAsk(ctx, *s, s.peers[i].origin, s.peers[i].key, timeout)
	}
}

// stallsOf is a member's answer as an observation carries it.
func stallsOf(answer statusStalls) (ClusterStallsState, *ClusterMemberStalls) {
	switch {
	case answer.unknown != "":
		return ClusterStallsUnknown, nil
	case answer.warning == nil:
		return ClusterStallsNone, nil
	}
	w := answer.warning
	return ClusterStallsWarning, &ClusterMemberStalls{Code: w.Code, Since: w.Since, Params: messages.ClusterStalls{
		Tier: w.Tier, RecordedTier: w.RecordedTier, SuggestedTier: w.SuggestedTier, Steps: w.Steps,
		ElectionTimeoutMS: w.ElectionTimeoutMS, ThresholdMS: w.ThresholdMS,
		LogWriteMaxMS: w.LogWriteMaxMS, LoopLateMaxMS: w.LoopLateMaxMS, LimitMS: w.LimitMS,
		OverMinutes: w.OverMinutes, WindowMinutes: w.WindowMinutes,
	}}
}

// stallsAdvice is the cluster's suggestion from the members' warnings. The
// members must run one tier, so it is the tier that covers the longest stall
// any warned member measured, whatever its code (a member that needs only a
// restart still needs the others on its tier), or the slower tier a member
// already records and waits to restart into, reached from the fastest tier
// a warned member runs (storagetier.ForMembers). When no tier covers that
// stall, the storage is too slow and no tier is named. nil while no member
// warns.
func (s clusterStatus) stallsAdvice() *ClusterStallsAdvice {
	if len(s.peers) == 0 && len(s.members) == 1 {
		// A single-member cluster has no peers to lose leadership to or roll
		// storage tiers across (GWKS-791).
		return nil
	}
	answers := []statusStalls{s.stalls}
	for _, peer := range s.peers {
		answers = append(answers, peer.stalls)
	}
	var running, recorded []storagetier.Tier
	var longest time.Duration
	warned := false
	for _, answer := range answers {
		w := answer.warning
		if w == nil {
			continue
		}
		warned = true
		longest = max(longest, time.Duration(max(w.LogWriteMaxMS, w.LoopLateMaxMS))*time.Millisecond)
		if tier, err := storagetier.Parse(w.Tier); err == nil {
			running = append(running, tier)
		}
		if w.Code == messages.ErrorClusterStallsTierRecorded {
			if tier, err := storagetier.Parse(w.RecordedTier); err == nil {
				recorded = append(recorded, tier)
			}
		}
	}
	if !warned {
		return nil
	}
	suggested, steps, ok := storagetier.ForMembers(running, longest, recorded...)
	if !ok {
		return &ClusterStallsAdvice{Code: messages.ErrorClusterStallsTooLongForAnyTier, LimitMS: storagetier.LongestCoveredStall().Milliseconds()}
	}
	advice := &ClusterStallsAdvice{Code: messages.ErrorClusterStallsExceedTier, SuggestedTier: string(suggested)}
	for _, step := range steps {
		advice.Steps = append(advice.Steps, string(step))
	}
	return advice
}

// formatStorageStalls writes the report's storage stall lines. While any
// member warns or could not say, every member gets a line: a warning's
// English text, the reason it could not say, or "none"; the cluster's
// suggestion closes the section. A quiet cluster gets one line.
func (s clusterStatus) formatStorageStalls(b *strings.Builder) {
	type line struct {
		id      uint64
		address string
		answer  statusStalls
	}
	lines := []line{{s.id, s.address, s.stalls}}
	for _, peer := range s.peers {
		lines = append(lines, line{peer.id, peer.address, peer.stalls})
	}
	var body strings.Builder
	quiet := true
	for _, l := range lines {
		if l.answer.unknown != "" || l.answer.warning != nil {
			quiet = false
		}
	}
	if quiet {
		fmt.Fprintln(b, "Storage stalls: none")
		return
	}
	for _, l := range lines {
		switch {
		case l.answer.unknown == "" && l.answer.warning == nil:
			fmt.Fprintf(&body, "  %d %s: none\n", l.id, l.address)
		case l.answer.unknown != "":
			fmt.Fprintf(&body, "  %d %s: unknown (%s)\n", l.id, l.address, l.answer.unknown)
		case l.answer.warning != nil:
			_, warning := stallsOf(l.answer)
			text := messages.ClusterStallsFallback(warning.Code, warning.Params)
			if text == "" {
				// A code from a newer member: its measures still say what it saw.
				text = fmt.Sprintf("%s (log writes up to %d ms, main loop up to %d ms late)", warning.Code, warning.Params.LogWriteMaxMS, warning.Params.LoopLateMaxMS)
			}
			fmt.Fprintf(&body, "  %d %s: %s\n", l.id, l.address, text)
		}
	}
	fmt.Fprintf(b, "Storage stalls:\n%s", body.String())
	switch advice := s.stallsAdvice(); {
	case advice == nil:
	case advice.Code == messages.ErrorClusterStallsTooLongForAnyTier:
		fmt.Fprintf(b, "  Cluster: a member stalls for longer than any storage tier allows (%d ms); move its data directory to faster storage, or the member to a less loaded host.\n", advice.LimitMS)
	default:
		fmt.Fprintf(b, "  Cluster: every member needs storage tier %s: on each member in turn run cluster-storage-tier --set and restart it, going through %s; or stop every member and use --offline to go to %s at once.\n",
			advice.SuggestedTier, strings.Join(advice.Steps, " → "), advice.SuggestedTier)
	}
}
