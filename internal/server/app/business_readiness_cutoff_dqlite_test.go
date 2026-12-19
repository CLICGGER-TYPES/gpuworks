//go:build linux && dqlite

package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// readyzAnswer is the entry's reference check timeout on every tier (ADR
// 0109 decision 14): readyz reads nothing to answer.
const readyzAnswer = 2 * time.Second

// memberReadinessGate is a closed member's gate in front of the business
// chain a member serves readyz through: its route's readiness, with the
// business reads running, over the API router on st.
func memberReadinessGate(t *testing.T, ctx context.Context, st *store.Store, e *materialEligibility) *businessHandlerGate {
	t.Helper()
	signer, err := auth.NewTokenSigner("private-member-readiness", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	refusals := newBusinessRefusals()
	forward := newMemberForward(nil, refusals, st.ObservedActionLeader, func() int { return 0 }, func() {})
	forward.readiness = newMemberReadiness(st, nil)
	reads, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	if !forward.readiness.begin() {
		t.Fatal("the member has no business reads")
	}
	go func() { defer close(done); forward.readiness.run(reads) }()
	t.Cleanup(func() { stop(); <-done })
	member := &App{store: st, memberState: memberState{materialEligibility: e}}
	gate := newBusinessHandlerGate()
	gate.requireMaterialEligibility()
	gate.setMaterialEligibility(e)
	gate.setBusinessHandler(memberServiceHandler(forward.wrap(refusals.serving(api.Router(api.Deps{Store: st, AuthSigner: signer}))), member, refusals))
	return gate
}

// A member left alone after the two others stop, on three real voters at
// each tier's election timing: from the stop, every readyz answers within the
// entry's 2 s check, and the member answers 503 no_known_leader within the
// bound decision 14 gives, with the proof itself still fresh. The bound is
// measured from the stop for a member that led, and from its node's own
// campaign for one that followed: a slow write in progress only delays that.
func TestNativeReadyzOfAMemberLeftAloneAnswersNoKnownLeaderInTime(t *testing.T) {
	for _, tc := range []struct {
		tier string
		// led is the bound from the stop for a member that led; followed
		// the bound from its node's campaign (the hold) for one that
		// followed. Each carries 1 s for the role records to arrive and the
		// probes' own spacing.
		led, followed time.Duration
		remainLeader  bool
	}{
		{"standard", 300*time.Millisecond + time.Second, 2*time.Second + time.Second, false},
		{"slow-storage@160ms", 4800*time.Millisecond + time.Second, 2400*time.Millisecond + time.Second, false},
		{"slow-storage@160ms", 4800*time.Millisecond + time.Second, 2400*time.Millisecond + time.Second, true},
	} {
		name := tc.tier + "/follower"
		if tc.remainLeader {
			name = tc.tier + "/leader"
		}
		t.Run(name, func(t *testing.T) {
			tier, err := storagetier.Parse(tc.tier)
			if err != nil {
				t.Fatal(err)
			}
			previous := cluster.ProcessStorageTier()
			t.Cleanup(func() { cluster.UseStorageTier(previous) })
			cluster.UseStorageTier(tier)
			f := newCandidateGrantFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
			defer cancel()
			leader, err := f.databases[0].Leader(ctx)
			if err != nil {
				t.Fatal(err)
			}
			remain := -1
			for i, database := range f.databases {
				if (database.ID == leader.ID) == tc.remainLeader {
					remain = i
					break
				}
			}
			st := f.stores[remain]
			// The member's own node must count itself a voter: one that has
			// not applied its promotion yet never campaigns, and readyz
			// leaves a non-voter to its business read.
			for deadline, voterFor := time.Now().Add(time.Minute), 0; voterFor < 5; time.Sleep(500 * time.Millisecond) {
				if node := st.DatabaseNodeLeader(); node.Known && !node.NonVoter {
					voterFor++
				} else {
					voterFor = 0
				}
				if time.Now().After(deadline) {
					t.Fatalf("the member's own node does not count itself a voter: %+v", st.DatabaseNodeLeader())
				}
			}
			e := newMaterialEligibility(time.Now, func(context.Context) (bool, error) { return true, nil }, materialReproofInterval)
			e.setProofTiming(materialProofTimingFor(tier))
			gate := memberReadinessGate(t, ctx, st, e)
			readyz := func() (*httptest.ResponseRecorder, time.Duration) {
				rec := httptest.NewRecorder()
				started := time.Now()
				gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil).WithContext(ctx))
				return rec, time.Since(started)
			}
			if ready, err := e.Reprove(ctx); !ready || err != nil {
				t.Fatal(ready, err)
			}
			// The first background read has to finish before the member is ready.
			for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
				if rec, _ := readyz(); rec.Code == http.StatusOK {
					break
				} else if time.Now().After(deadline) {
					t.Fatalf("readyz before the stop: %d %q %s", rec.Code, rec.Header().Get(businessRefusalHeader), rec.Body.String())
				}
			}
			stopped := time.Now()
			for i, database := range f.databases {
				if i != remain {
					if err := database.Close(); err != nil {
						t.Fatal(err)
					}
				}
			}
			var refusedAt time.Time
			for attempt := 0; time.Since(stopped) < 15*time.Second; attempt++ {
				// The proof is fresh: readiness is decided by the node alone.
				if ready, err := e.Reprove(ctx); !ready || err != nil {
					t.Fatal(ready, err)
				}
				rec, took := readyz()
				code := rec.Header().Get(businessRefusalHeader)
				t.Logf("readyz %d at %s: %d %q after %s", attempt, time.Since(stopped).Round(time.Millisecond), rec.Code, code, took.Round(time.Millisecond))
				if took >= readyzAnswer {
					t.Errorf("readyz %d at %s took %s, past the entry's %s check", attempt, time.Since(stopped).Round(time.Millisecond), took.Round(time.Millisecond), readyzAnswer)
				}
				if rec.Code == http.StatusServiceUnavailable && code == refusalNoKnownLeader {
					if refusedAt.IsZero() {
						refusedAt = time.Now()
					}
				} else if !refusedAt.IsZero() {
					t.Errorf("readyz %d answered %d %q after the member had answered %q", attempt, rec.Code, code, refusalNoKnownLeader)
				}
				time.Sleep(500 * time.Millisecond)
			}
			node := st.DatabaseNodeLeader()
			if refusedAt.IsZero() {
				t.Fatalf("the member left alone never answered 503 %q; its node says %+v", refusalNoKnownLeader, node)
			}
			if node.Known {
				t.Fatalf("the member's node still names a leader: %+v", node)
			}
			if tc.remainLeader {
				if took := refusedAt.Sub(stopped); took > tc.led {
					t.Errorf("the member that led answered %q %s after the stop, want within %s", refusalNoKnownLeader, took, tc.led)
				}
				if !node.NoMajority {
					t.Errorf("the member that led did not record a step-down for want of a majority: %+v", node)
				}
				return
			}
			// The node's own record of when it stopped knowing a leader.
			if took := refusedAt.Sub(node.Since); node.Since.Before(stopped) || took > tc.followed {
				t.Errorf("the member that followed answered %q %s after its node lost the leader (%s after the stop), want within %s",
					refusalNoKnownLeader, took, node.Since.Sub(stopped), tc.followed)
			}
		})
	}
}

// With a majority and the business pool's four connections all held, a
// member's readyz still answers 200 within the entry's check: its read runs
// on connections of its own (ADR 0109 decision 14). On master the read queued
// behind the held connections and answered request_deadline at its bound.
func TestNativeReadyzDoesNotQueueBehindTheBusinessPool(t *testing.T) {
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	st := f.stores[0]
	e := newMaterialEligibility(time.Now, func(context.Context) (bool, error) { return true, nil }, materialReproofInterval)
	gate := memberReadinessGate(t, ctx, st, e)
	if ready, err := e.Reprove(ctx); !ready || err != nil {
		t.Fatal(ready, err)
	}
	readyz := func() (*httptest.ResponseRecorder, time.Duration) {
		rec := httptest.NewRecorder()
		started := time.Now()
		gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil).WithContext(ctx))
		return rec, time.Since(started)
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if rec, _ := readyz(); rec.Code == http.StatusOK {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("readyz before holding the pool: %d %q", rec.Code, rec.Header().Get(businessRefusalHeader))
		}
	}
	pool, err := st.DB().DB()
	if err != nil {
		t.Fatal(err)
	}
	if open := pool.Stats().MaxOpenConnections; open != 4 {
		t.Fatalf("the business pool has %d connections, want 4", open)
	}
	for range 4 {
		conn, err := pool.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
	}
	held, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	if _, err := pool.Conn(held); err == nil {
		t.Fatal("the business pool still hands out a connection")
	}
	// Several of the reader's periods, past the standard bound.
	for started := time.Now(); time.Since(started) < 6*time.Second; time.Sleep(500 * time.Millisecond) {
		if ready, err := e.Reprove(ctx); !ready || err != nil {
			t.Fatal(ready, err)
		}
		rec, took := readyz()
		if rec.Code != http.StatusOK || took >= readyzAnswer {
			t.Fatalf("readyz with the business pool held: %d %q after %s", rec.Code, rec.Header().Get(businessRefusalHeader), took)
		}
	}
}

// freezeDatabaseHelperForTest pauses the helper process serving addr with
// SIGSTOP so the surviving follower receives no graceful leadership handover
// and stays a follower while quorum is lost. Cleanup resumes it with SIGCONT
// before the fixture closes its databases.
func freezeDatabaseHelperForTest(t *testing.T, addr string) {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if err != nil {
			continue
		}
		args := strings.Split(string(raw), "\x00")
		if len(args) > 0 && strings.Contains(args[0], "gpuworks-dqlite") && slices.Contains(args[1:], addr) {
			if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGCONT) })
			return
		}
	}
	t.Fatalf("database helper process not found for %s", addr)
}

// GWKS-906 regression: on slow-storage@200ms, when both the leader and the
// idle follower stop abruptly without handing leadership over, the surviving
// follower must stay a follower, answer every readyz within 2 s, transition to
// 503 no_known_leader within election_start + hold (3 s) + 1 s, and never
// return 200 again once it has started refusing.
func TestNativeReadyzOfASurvivingFollowerWithoutHandoverNeverFlapsBackTo200(t *testing.T) {
	tier, err := storagetier.Parse("slow-storage@200ms")
	if err != nil {
		t.Fatal(err)
	}
	previous := cluster.ProcessStorageTier()
	t.Cleanup(func() { cluster.UseStorageTier(previous) })
	cluster.UseStorageTier(tier)

	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	leader, err := f.databases[0].Leader(ctx)
	if err != nil {
		t.Fatal(err)
	}
	remain := -1
	for i, database := range f.databases {
		if database.ID != leader.ID {
			remain = i
			break
		}
	}
	st := f.stores[remain]
	for deadline, voterFor := time.Now().Add(time.Minute), 0; voterFor < 5; time.Sleep(500 * time.Millisecond) {
		if node := st.DatabaseNodeLeader(); node.Known && !node.NonVoter {
			voterFor++
		} else {
			voterFor = 0
		}
		if time.Now().After(deadline) {
			t.Fatalf("the surviving follower does not count itself a voter: %+v", st.DatabaseNodeLeader())
		}
	}
	e := newMaterialEligibility(time.Now, func(context.Context) (bool, error) { return true, nil }, materialReproofInterval)
	e.setProofTiming(materialProofTimingFor(tier))
	gate := memberReadinessGate(t, ctx, st, e)
	if ready, err := e.Reprove(ctx); !ready || err != nil {
		t.Fatal(ready, err)
	}
	readyz := func() (*httptest.ResponseRecorder, time.Duration) {
		rec := httptest.NewRecorder()
		started := time.Now()
		gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil).WithContext(ctx))
		return rec, time.Since(started)
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if rec, _ := readyz(); rec.Code == http.StatusOK {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("readyz before the stop: %d %q", rec.Code, rec.Header().Get(businessRefusalHeader))
		}
	}

	stopped := time.Now()
	for i, database := range f.databases {
		if i != remain {
			freezeDatabaseHelperForTest(t, database.Address)
		}
	}

	var first503At, noKnownLeaderAt time.Time
	for attempt := 0; time.Since(stopped) < 18*time.Second; attempt++ {
		if ready, err := e.Reprove(ctx); !ready || err != nil {
			t.Fatal(ready, err)
		}
		rec, took := readyz()
		code := rec.Header().Get(businessRefusalHeader)
		if took >= readyzAnswer {
			t.Errorf("readyz %d at %s took %s, past %s", attempt, time.Since(stopped).Round(time.Millisecond), took.Round(time.Millisecond), readyzAnswer)
		}
		if local := st.DatabaseLocalLeadership(); local.Leading {
			t.Errorf("surviving follower unexpectedly became leader at %s: %+v", time.Since(stopped).Round(time.Millisecond), local)
		}
		if rec.Code == http.StatusServiceUnavailable {
			if first503At.IsZero() {
				first503At = time.Now()
			}
			if code == refusalNoKnownLeader && noKnownLeaderAt.IsZero() {
				noKnownLeaderAt = time.Now()
			} else if !noKnownLeaderAt.IsZero() && code != refusalNoKnownLeader {
				t.Errorf("readyz %d at %s regressed from %q to 503 %q after %s",
					attempt, time.Since(stopped).Round(time.Millisecond), refusalNoKnownLeader, code, noKnownLeaderAt.Sub(stopped).Round(time.Millisecond))
			}
		} else if !first503At.IsZero() {
			t.Errorf("readyz %d at %s flapped back to %d %q after refusing at %s",
				attempt, time.Since(stopped).Round(time.Millisecond), rec.Code, code, first503At.Sub(stopped).Round(time.Millisecond))
		}
		time.Sleep(500 * time.Millisecond)
	}
	node := st.DatabaseNodeLeader()
	if noKnownLeaderAt.IsZero() {
		t.Fatalf("surviving follower never answered 503 %q; node=%+v", refusalNoKnownLeader, node)
	}
	if node.Known || node.NoMajority {
		t.Fatalf("surviving follower node state = %+v, want Known=false NoMajority=false", node)
	}
	bound := cluster.NodeLeaderHold(tier) + time.Second
	if took := noKnownLeaderAt.Sub(node.Since); node.Since.Before(stopped) || took > bound {
		t.Errorf("surviving follower answered %q %s after losing leader (%s after stop), want within %s",
			refusalNoKnownLeader, took, node.Since.Sub(stopped), bound)
	}
}
