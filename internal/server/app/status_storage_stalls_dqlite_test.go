//go:build linux && dqlite

package app

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func exceedWarning(tier, suggested string, steps ...string) *enrollment.ClusterStorageStalls {
	return &enrollment.ClusterStorageStalls{Code: messages.ErrorClusterStallsExceedTier, Tier: tier, RecordedTier: tier,
		ElectionTimeoutMS: 750, ThresholdMS: 600, LogWriteMaxMS: 1900, LoopLateMaxMS: 1580, OverMinutes: 4, WindowMinutes: 15,
		SuggestedTier: suggested, Steps: steps, Since: time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC)}
}

// The report words each member's answer: a warning in its English text, a
// member that could not say as unknown with the reason, and closes with what
// the whole cluster needs, the slowest tier any member needs.
func TestStatusReportWordsEachMembersStorageStalls(t *testing.T) {
	slower := exceedWarning("slow-storage", "slow-storage@190ms", "slow-storage@160ms", "slow-storage@190ms")
	slower.LogWriteMaxMS = 2252
	s := clusterStatus{id: 7, address: "10.0.0.7:9001",
		stalls: statusStalls{warning: exceedWarning("slow-storage", "slow-storage@160ms", "slow-storage@160ms")},
		peers: []statusPeer{
			{id: 8, address: "10.0.0.8:9001", stalls: statusStalls{warning: slower}},
			{id: 9, address: "10.0.0.9:9001", stalls: statusStalls{unknown: "its program does not know the question"}},
			{id: 10, address: "10.0.0.10:9001", stalls: statusStalls{}},
		}}
	var b strings.Builder
	s.formatStorageStalls(&b)
	want := "Storage stalls:\n" +
		"  7 10.0.0.7:9001: In 4 of the last 15 minutes this member stalled longer than storage tier slow-storage allows (600 ms): log writes up to 1900 ms, main loop up to 1580 ms late. On each member in turn, change the storage tier and restart, going through slow-storage@160ms.\n" +
		"  8 10.0.0.8:9001: In 4 of the last 15 minutes this member stalled longer than storage tier slow-storage allows (600 ms): log writes up to 2252 ms, main loop up to 1580 ms late. On each member in turn, change the storage tier and restart, going through slow-storage@160ms → slow-storage@190ms.\n" +
		"  9 10.0.0.9:9001: unknown (its program does not know the question)\n" +
		"  10 10.0.0.10:9001: none\n" +
		"  Cluster: every member needs storage tier slow-storage@190ms: on each member in turn run cluster-storage-tier --set and restart it, going through slow-storage@160ms → slow-storage@190ms; or stop every member and use --offline to go to slow-storage@190ms at once.\n"
	if b.String() != want {
		t.Fatalf("report\n got %s\nwant %s", b.String(), want)
	}

	// One member too slow for any tier: the cluster names no tier.
	s.peers[1].stalls = statusStalls{warning: &enrollment.ClusterStorageStalls{Code: messages.ErrorClusterStallsTooLongForAnyTier, Tier: "slow-storage",
		ElectionTimeoutMS: 750, ThresholdMS: 600, LogWriteMaxMS: 2543, LoopLateMaxMS: 1853, OverMinutes: 15, WindowMinutes: 15, LimitMS: 2400}}
	b.Reset()
	s.formatStorageStalls(&b)
	if !strings.Contains(b.String(), "  9 10.0.0.9:9001: In 15 of the last 15 minutes this member stalled past 600 ms, the longest more than any tier allows (2400 ms): log writes up to 2543 ms, main loop up to 1853 ms late. Move its data directory to faster storage or a less loaded host.\n") ||
		!strings.HasSuffix(b.String(), "  Cluster: a member stalls for longer than any storage tier allows (2400 ms); move its data directory to faster storage, or the member to a less loaded host.\n") {
		t.Fatalf("too slow:\n%s", b.String())
	}

	// A member that needs only a restart still needs the others on a tier
	// that covers its stalls: the tier it records, not a faster one that
	// would undo it.
	recorded := &enrollment.ClusterStorageStalls{Code: messages.ErrorClusterStallsTierRecorded, Tier: "slow-storage", RecordedTier: "slow-storage@160ms",
		ElectionTimeoutMS: 750, ThresholdMS: 600, LogWriteMaxMS: 1700, LoopLateMaxMS: 2, OverMinutes: 3, WindowMinutes: 15}
	s = clusterStatus{id: 7, address: "10.0.0.7:9001", stalls: statusStalls{warning: recorded}}
	b.Reset()
	s.formatStorageStalls(&b)
	if b.String() != "Storage stalls:\n  7 10.0.0.7:9001: In 3 of the last 15 minutes this member stalled longer than storage tier slow-storage allows (600 ms): log writes up to 1700 ms, main loop up to 2 ms late. It already records slow-storage@160ms, which covers that: restart this member.\n"+
		"  Cluster: every member needs storage tier slow-storage@160ms: on each member in turn run cluster-storage-tier --set and restart it, going through slow-storage@160ms; or stop every member and use --offline to go to slow-storage@160ms at once.\n" {
		t.Fatalf("recorded:\n%s", b.String())
	}

	// A code from a newer member still shows its measures.
	s = clusterStatus{id: 7, address: "10.0.0.7:9001", stalls: statusStalls{warning: &enrollment.ClusterStorageStalls{Code: "CLUSTER_STALLS_SOMETHING_NEW", Tier: "slow-storage", LogWriteMaxMS: 900, LoopLateMaxMS: 3}}}
	b.Reset()
	s.formatStorageStalls(&b)
	if !strings.Contains(b.String(), "  7 10.0.0.7:9001: CLUSTER_STALLS_SOMETHING_NEW (log writes up to 900 ms, main loop up to 3 ms late)\n") {
		t.Fatalf("unknown code:\n%s", b.String())
	}

	s = clusterStatus{id: 7, address: "10.0.0.7:9001", peers: []statusPeer{{id: 8, address: "10.0.0.8:9001"}}}
	b.Reset()
	s.formatStorageStalls(&b)
	if b.String() != "Storage stalls: none\n" {
		t.Fatalf("quiet:\n%s", b.String())
	}
}

// The cluster's suggestion rolls from the fastest tier a warned member runs:
// a member still on standard needs more steps than one already on
// slow-storage.
func TestClusterStallsAdviceRollsFromTheFastestRunningTier(t *testing.T) {
	standard := exceedWarning("standard", "slow-storage@100ms", "slow-storage@30ms", "slow-storage@100ms")
	standard.LogWriteMaxMS, standard.LoopLateMaxMS = 1100, 2
	s := clusterStatus{stalls: statusStalls{warning: standard},
		peers: []statusPeer{{id: 8, stalls: statusStalls{warning: exceedWarning("slow-storage", "slow-storage@160ms", "slow-storage@160ms")}}}}
	got := s.stallsAdvice()
	want := &ClusterStallsAdvice{Code: messages.ErrorClusterStallsExceedTier, SuggestedTier: "slow-storage@160ms",
		Steps: []string{"slow-storage@30ms", "slow-storage@100ms", "slow-storage@160ms"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("advice = %+v, want %+v", got, want)
	}
	if (clusterStatus{peers: []statusPeer{{stalls: statusStalls{unknown: "no answer"}}}}).stallsAdvice() != nil {
		t.Fatal("an unknown answer made a suggestion")
	}
}

// The observation asks every member on the listener the leader reported for
// it, bound to that member's key, and this member on its own; a member with
// no listener to ask, or whose database port does not answer, is unknown,
// not quiet, and is not asked.
func TestClusterObservationCarriesEachMembersStorageStalls(t *testing.T) {
	previous := statusStallsAsk
	t.Cleanup(func() { statusStallsAsk = previous })
	type asked struct{ origin, key string }
	var calls []asked
	answers := map[string]statusStalls{
		"https://10.0.0.7:8443": {warning: exceedWarning("slow-storage", "slow-storage@160ms", "slow-storage@160ms")},
		"https://10.0.0.8:8443": {},
	}
	statusStallsAsk = func(_ context.Context, _ clusterStatus, origin, key string, _ time.Duration) statusStalls {
		calls = append(calls, asked{origin, key})
		return answers[origin]
	}
	s := clusterStatus{id: 7, address: "10.0.0.7:9001", enrollmentListen: "10.0.0.7:8443",
		members: []statusMember{{id: 7, address: "10.0.0.7:9001", role: "voter", source: "live raft"},
			{id: 8, address: "10.0.0.8:9001", role: "voter", source: "live raft"},
			{id: 9, address: "10.0.0.9:9001", role: "voter", source: "live raft"},
			{id: 10, address: "10.0.0.10:9001", role: "voter", source: "live raft"}},
		peers: []statusPeer{{id: 8, address: "10.0.0.8:9001", database: "open", origin: "https://10.0.0.8:8443", key: "k8"}, {id: 9, address: "10.0.0.9:9001"},
			{id: 10, address: "10.0.0.10:9001", database: "connection refused", origin: "https://10.0.0.10:8443", key: "k10"}}}
	s.observeStorageStalls(context.Background(), time.Second)
	if want := []asked{{"https://10.0.0.7:8443", ""}, {"https://10.0.0.8:8443", "k8"}}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("asked %+v, want %+v", calls, want)
	}
	o := s.observation()
	states := map[uint64]ClusterStallsState{}
	var self ClusterObservedMember
	for _, m := range o.Members {
		states[m.ID] = m.StorageStalls
		if m.Self {
			self = m
		}
		if (m.StorageStalls == ClusterStallsWarning) != (m.Stalls != nil) {
			t.Fatalf("member %d: %+v", m.ID, m)
		}
	}
	if want := map[uint64]ClusterStallsState{7: ClusterStallsWarning, 8: ClusterStallsNone, 9: ClusterStallsUnknown, 10: ClusterStallsUnknown}; !reflect.DeepEqual(states, want) {
		t.Fatalf("states = %v, want %v", states, want)
	}
	if self.Stalls == nil || self.Stalls.Code != messages.ErrorClusterStallsExceedTier || self.Stalls.Params.SuggestedTier != "slow-storage@160ms" ||
		self.Stalls.Params.LogWriteMaxMS != 1900 || !self.Stalls.Since.Equal(time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC)) {
		t.Fatalf("self warning = %+v", self.Stalls)
	}
	if o.StorageStalls == nil || o.StorageStalls.SuggestedTier != "slow-storage@160ms" || !reflect.DeepEqual(o.StorageStalls.Steps, []string{"slow-storage@160ms"}) {
		t.Fatalf("cluster advice = %+v", o.StorageStalls)
	}
}

// No member warns, but a peer's database port does not answer: the report
// lists every member, says why that peer was not asked, and suggests nothing.
func TestStatusReportSaysWhyAMemberWasNotAsked(t *testing.T) {
	previous := statusStallsAsk
	t.Cleanup(func() { statusStallsAsk = previous })
	statusStallsAsk = func(context.Context, clusterStatus, string, string, time.Duration) statusStalls {
		return statusStalls{}
	}
	s := clusterStatus{id: 7, address: "10.0.0.7:9001", enrollmentListen: "10.0.0.7:8443",
		peers: []statusPeer{{id: 8, address: "10.0.0.8:9001", database: "open", origin: "https://10.0.0.8:8443", key: "k8"},
			{id: 9, address: "10.0.0.9:9001", database: "connection refused", origin: "https://10.0.0.9:8443", key: "k9"}}}
	s.observeStorageStalls(context.Background(), time.Second)
	var b strings.Builder
	s.formatStorageStalls(&b)
	want := "Storage stalls:\n" +
		"  7 10.0.0.7:9001: none\n" +
		"  8 10.0.0.8:9001: none\n" +
		"  9 10.0.0.9:9001: unknown (not asked: its database is connection refused)\n"
	if b.String() != want {
		t.Fatalf("report\n got %s\nwant %s", b.String(), want)
	}
}

// A single-member cluster has no peers to roll storage tiers across; both
// stallsAdvice and the status report omit the cluster rolling-tier advice
// (GWKS-791).
func TestSingleMemberClusterStatusOmitsStorageTierAdvice(t *testing.T) {
	s := clusterStatus{
		id:      7,
		address: "10.0.0.7:9001",
		members: []statusMember{{id: 7, address: "10.0.0.7:9001", role: "voter", source: "live raft"}},
		stalls:  statusStalls{warning: exceedWarning("standard", "slow-storage@100ms", "slow-storage@30ms", "slow-storage@100ms")},
	}
	if advice := s.stallsAdvice(); advice != nil {
		t.Fatalf("single-member stallsAdvice = %+v, want nil", advice)
	}
	var b strings.Builder
	s.formatStorageStalls(&b)
	if strings.Contains(b.String(), "  Cluster:") {
		t.Fatalf("single-member status report included cluster tier advice:\n%s", b.String())
	}
}
