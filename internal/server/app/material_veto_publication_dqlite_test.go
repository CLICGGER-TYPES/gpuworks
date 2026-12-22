//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

// GWKS-766 on three native members. `cluster-storage-tier --set` rewrites
// cluster-enrollment/config.json, which is this member's identity material,
// so after the restart its own bytes differ from its publication. The first
// replication pass finds that (a verdict, which closes the member), repairs
// it and republishes. The verdict must still close every proof that ran
// against the old publication, but not a proof that started after the
// republication: that one re-reads the pointers and stands on its own. Before
// the fix the verdict was carried to the end of the pass and closed both, so
// a restarted member whose fresh proof had just opened was closed again and
// waited one more proof round.
//
// The periodic check of installed material carries its verdict the same way,
// and is checked in the same run: after the startup pass, the tier is
// changed again while the member runs. A verdict that a publication does not
// change (a peer lost its installed copy) still closes the pass, so that the
// next pass forces the installation that repairs it.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags dqlite,nosqlite3 -count=1 \
//	  -run TestNativeMaterialVerdictClosesOnlyProofsBeforeItsRepublication ./internal/server/app
func TestNativeMaterialVerdictClosesOnlyProofsBeforeItsRepublication(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 420*time.Second)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	for i := range f.bundles {
		// Setup only: on a loaded machine a peer may answer that the
		// manifest changed while it checked; the next pass completes it.
		var err error
		for range 3 {
			if err = replicateRequiredMaterials(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], "", true, enrollmentNativeLog()); err == nil {
				break
			}
		}
		if err != nil {
			t.Fatalf("initial publication of member %d: %v", i, err)
		}
	}
	// Each call records a tier the member has not recorded before, so its
	// configuration bytes always change, whichever subtests run.
	step := 0
	retier := func() {
		t.Helper()
		step++
		tier, err := storagetier.Parse(fmt.Sprintf("slow-storage@%dms", 50+step))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := RecordStorageTier(f.bundles[0].dataDir, tier); err != nil {
			t.Fatalf("record storage tier %s: %v", tier, err)
		}
	}

	t.Run("a proof after the republication stays open", func(t *testing.T) {
		m := startVetoMember(t, ctx, f)
		retier()
		proof := m.proveOnFirst(f, isManifestMaterialize)
		m.run(ctx)
		m.afterProofPassEnds(t, ctx, proof, "startup")
		m.assertProofStands(t, proof, "startup")

		// The member keeps running; its periodic check finds the next change.
		m.settle(t, ctx)
		retier()
		proof = m.proveOnFirst(f, isManifestMaterialize)
		m.afterProofPassEnds(t, ctx, proof, "periodic")
		m.assertProofStands(t, proof, "periodic")
	})

	t.Run("a proof before the republication is closed", func(t *testing.T) {
		m := startVetoMember(t, ctx, f)
		retier()
		proof := m.proveOnFirst(f, isReplicaReadback)
		m.run(ctx)
		m.afterProofPassEnds(t, ctx, proof, "startup")
		m.assertProofClosed(t, proof, "startup", closeMaterialStartup)

		m.settle(t, ctx)
		retier()
		proof = m.proveOnFirst(f, isReplicaReadback)
		m.afterProofPassEnds(t, ctx, proof, "periodic")
		m.assertProofClosed(t, proof, "periodic", closeMaterialCheck)
	})

	t.Run("the restart check names the difference from the publication", func(t *testing.T) {
		retier()
		sourceID, sourceKey, expected, members, err := materialSenderMembers(ctx, f.stores[0], f.bundles[0])
		if err != nil {
			t.Fatal(err)
		}
		_, err = checkMaterialReplicationRestart(ctx, f.bundles[0].dataDir, f.stores[0], f.bundles[0], sourceID, sourceKey, expected, members, nil)
		if !errors.Is(err, errMaterialRestartUnpublishedBytes) || !materialReplicationFailureInvalidates(err) {
			t.Fatalf("restart check after an offline identity change closes=%v: %v", materialReplicationFailureInvalidates(err), err)
		}
		// Bring the publication up to date for the next case.
		if err := replicateRequiredMaterials(ctx, f.bundles[0].dataDir, f.stores[0], f.bundles[0], "", true, enrollmentNativeLog()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a pass that publishes nothing closes at its end", func(t *testing.T) {
		m := startVetoMember(t, ctx, f)
		retier()
		// Both peers drop every request: the pass cannot publish.
		m.intercept(f, func(index int, _ http.ResponseWriter, _ *http.Request) bool {
			if index == 0 {
				return false
			}
			panic(http.ErrAbortHandler)
		})
		m.run(ctx)
		// The first pass is the first sighting of the changed file: pending,
		// it closes nothing (ADR 0148 decision 3). The next pass sees the same
		// bytes, a stable difference, and the startup verdict stands.
		m.passesEnd(t, ctx, 1)
		if closes := m.causesSince(0); slices.ContainsFunc(closes, func(c admissionCloseCause) bool { return c != closeProofExpired }) {
			t.Fatalf("closes %v after the first sighting of the change, want none", closes)
		}
		for {
			causes := m.causesSince(0)
			startup := slices.Index(causes, closeMaterialStartup)
			pass := slices.Index(causes, closeMaterialPass)
			if startup >= 0 && pass > startup {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatalf("closes %v: want the startup verdict, then the pass that published nothing closing at its end", causes)
			case <-time.After(50 * time.Millisecond):
			}
		}
		if got := m.passFailures(); !slices.ContainsFunc(got, func(err error) bool {
			return errors.Is(err, errMaterialRestartUnpublishedBytes)
		}) {
			t.Fatalf("pass failures %v do not carry the startup verdict", got)
		}
	})

	t.Run("a verdict a publication does not change closes its pass and is repaired next", func(t *testing.T) {
		// Bring the publication up to date after the previous case.
		if err := replicateRequiredMaterials(ctx, f.bundles[0].dataDir, f.stores[0], f.bundles[0], "", true, enrollmentNativeLog()); err != nil {
			t.Fatal(err)
		}
		m := startVetoMember(t, ctx, f)
		m.run(ctx)
		m.settle(t, ctx)
		// A peer loses its installed copy; its canonical bytes stay, so the
		// source's manifest, and its publication, do not change.
		consumer := filepath.Join(filepath.Dir(f.receivers[1].Root()), "dl", "tiny-agent")
		want, err := os.ReadFile(consumer)
		if err != nil {
			t.Fatal(err)
		}
		before := len(m.causesSince(0))
		if err := os.Remove(consumer); err != nil {
			t.Fatal(err)
		}
		// The periodic check finds it at the next full pass. Its pass must
		// close on the verdict (without that close it ends as a success, and
		// each later check closes the member again), and the pass that
		// follows, a forced one, reinstalls.
		for {
			closes := m.causesSince(before)
			if check := slices.Index(closes, closeMaterialCheck); check >= 0 && slices.Contains(closes[check:], closeMaterialPass) {
				break
			}
			if checks := slices.DeleteFunc(slices.Clone(closes), func(c admissionCloseCause) bool { return c != closeMaterialCheck }); len(checks) > 1 {
				t.Fatalf("closes %v: the check closed again without its pass closing", closes)
			}
			select {
			case <-ctx.Done():
				t.Fatalf("closes %v: want the periodic check's verdict, then its pass closing", closes)
			case <-time.After(50 * time.Millisecond):
			}
		}
		m.passesEnd(t, ctx, 1)
		if got, err := os.ReadFile(consumer); err != nil || string(got) != string(want) {
			t.Fatalf("the pass after the close did not reinstall the peer's copy: %q %v (closes %v)", got, err, m.causesSince(before))
		}
	})
}

// vetoMember is member 0 of the fixture running its material replication
// loop, with a real proof the test starts at chosen moments of a pass.
type vetoMember struct {
	a        *App
	gate     *materialEligibility
	tracker  *materialRequestTracker
	mu       sync.Mutex
	causes   []admissionCloseCause
	failures []error
	cancel   context.CancelFunc
	done     chan struct{}
}

type vetoProof struct {
	done   chan struct{}
	ready  bool
	err    error
	closes int // closes recorded before the proof returned
	open   bool
}

func startVetoMember(t *testing.T, ctx context.Context, f *candidateGrantFixture) *vetoMember {
	t.Helper()
	dataDir := f.bundles[0].dataDir
	m := &vetoMember{tracker: newMaterialRequestTracker()}
	m.gate = newMaterialEligibility(time.Now, func(ctx context.Context) (bool, error) {
		return checkJoinedStoreMaterialReadiness(ctx, f.stores[0], f.bundles[0], f.databases[0].ID, Config{DataDir: dataDir})
	}, materialReproofInterval)
	m.gate.SetOnInvalidated(func(cause admissionCloseCause) {
		m.mu.Lock()
		m.causes = append(m.causes, cause)
		m.mu.Unlock()
	})
	// The loop serves the holder routes of member 0's receiver, as an
	// enrolled member's does.
	m.a = &App{cfg: Config{DataDir: dataDir}, store: f.stores[0], log: slog.New(vetoLog{m}), memberState: memberState{
		enrollment:          &enrollmentServer{materialRequests: m.tracker, materialReceiver: f.receivers[0]},
		materialEligibility: m.gate,
	}}
	// A failed subtest must not leave its loop or hook to the next one.
	t.Cleanup(func() {
		m.intercept(f, nil)
		m.stop()
	})
	return m
}

func (m *vetoMember) intercept(f *candidateGrantFixture, fn func(int, http.ResponseWriter, *http.Request) bool) {
	f.mu.Lock()
	f.intercept = fn
	f.mu.Unlock()
}

// run starts the loop. Its interval of one second makes a pass begin soon
// after each one ends, which is how the test knows the loop has handled the
// previous pass's result; full passes still come only every five intervals.
func (m *vetoMember) run(ctx context.Context) {
	runCtx, cancel := context.WithCancel(ctx)
	m.cancel, m.done = cancel, make(chan struct{})
	go func() {
		defer close(m.done)
		m.a.runMaterialReplication(runCtx, time.Second)
	}()
}

func (m *vetoMember) stop() {
	if m.cancel == nil {
		return
	}
	m.cancel()
	<-m.done
}

func (m *vetoMember) causesSince(n int) []admissionCloseCause {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.causes[n:])
}

func (m *vetoMember) passFailures() []error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.failures)
}

func (m *vetoMember) idle() chan struct{} {
	return m.tracker.IdleChan()
}

// nextPass waits until a pass other than the one whose idle channel is
// given has begun.
func (m *vetoMember) nextPass(t *testing.T, ctx context.Context, previous chan struct{}) chan struct{} {
	t.Helper()
	for {
		if current := m.idle(); current != previous {
			select {
			case <-current:
			default:
				return current
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("no further replication pass began")
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// settle waits until a pass that is not forced to install has begun: a
// failed pass makes the next full pass a forced one, which skips the check
// of installed material. Three passes span the forced pass that may follow
// a failure; nothing but the proof's own expiry may close meanwhile.
func (m *vetoMember) settle(t *testing.T, ctx context.Context) {
	t.Helper()
	before := len(m.causesSince(0))
	m.passesEnd(t, ctx, 3)
	// The gate has no worker renewing it, so its proof may run out.
	if closes := m.causesSince(before); slices.ContainsFunc(closes, func(c admissionCloseCause) bool { return c != closeProofExpired }) {
		t.Fatalf("the member closed while settling: %v", closes)
	}
}

// passesEnd waits for n passes from the first one to end and the next one to
// begin, so the loop has acted on the result of the n-th.
func (m *vetoMember) passesEnd(t *testing.T, ctx context.Context, n int) {
	t.Helper()
	var current chan struct{}
	for range n {
		current = m.nextPass(t, ctx, current)
		select {
		case <-current:
		case <-ctx.Done():
			t.Fatal("the replication pass did not end")
		}
	}
	m.nextPass(t, ctx, current)
}

// proveOnFirst holds the first request to a peer that match accepts until a
// proof of member 0 has run to its end. The pass that sent the request waits
// for its answer, so the proof starts and ends at that point of the pass.
func (m *vetoMember) proveOnFirst(f *candidateGrantFixture, match func(*http.Request) bool) *vetoProof {
	proof := &vetoProof{done: make(chan struct{})}
	// Only the first match holds its request; any other, including the
	// proof's own traffic, passes straight through.
	var claimed atomic.Bool
	m.intercept(f, func(index int, _ http.ResponseWriter, r *http.Request) bool {
		if index == 0 || !match(r) || !claimed.CompareAndSwap(false, true) {
			return false
		}
		proof.ready, proof.err = m.gate.Reprove(r.Context())
		proof.open = m.gate.Eligible()
		m.mu.Lock()
		proof.closes = len(m.causes)
		m.mu.Unlock()
		close(proof.done)
		return false
	})
	return proof
}

// afterProofPassEnds waits for the proof, then for the pass it ran in to end
// and the loop to begin another.
func (m *vetoMember) afterProofPassEnds(t *testing.T, ctx context.Context, proof *vetoProof, stage string) {
	t.Helper()
	select {
	case <-proof.done:
	case <-ctx.Done():
		t.Fatalf("%s: the pass never reached the point where the proof runs", stage)
	}
	if !proof.ready || proof.err != nil || !proof.open {
		t.Fatalf("%s: the proof did not open the member: ready=%v open=%v err=%v", stage, proof.ready, proof.open, proof.err)
	}
	during := m.idle()
	select {
	case <-during:
	case <-ctx.Done():
		t.Fatalf("%s: the pass with the proof did not end", stage)
	}
	m.nextPass(t, ctx, during)
}

// assertProofStands requires that nothing but the proof's own expiry closed
// it: the gate has no worker renewing it, so on a slow machine its window may
// run out before the pass ends, and that is not what is checked here.
func (m *vetoMember) assertProofStands(t *testing.T, proof *vetoProof, stage string) {
	t.Helper()
	closes := m.causesSince(proof.closes)
	expired := slices.Contains(closes, closeProofExpired)
	if slices.ContainsFunc(closes, func(c admissionCloseCause) bool { return c != closeProofExpired }) || (!expired && !m.gate.Eligible()) {
		t.Fatalf("%s: a proof that started after the republication was closed by %v (eligible=%v)", stage, closes, m.gate.Eligible())
	}
}

// assertProofClosed requires the verdict's own close (cause) after the proof:
// an expiry alone, which a loaded machine can bring, does not count.
func (m *vetoMember) assertProofClosed(t *testing.T, proof *vetoProof, stage string, cause admissionCloseCause) {
	t.Helper()
	if closes := m.causesSince(proof.closes); !slices.Contains(closes, cause) || m.gate.Eligible() {
		t.Fatalf("%s: a proof against the old publication was not closed by its verdict (want %s, closes %v, eligible=%v)", stage, cause, closes, m.gate.Eligible())
	}
}

// isManifestMaterialize is the installation of the new manifest on a peer,
// which the source sends only once the publication has committed.
func isManifestMaterialize(r *http.Request) bool {
	return r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, materialManifestPath+"/") && strings.HasSuffix(r.URL.Path, "/materialize")
}

// isReplicaReadback is the read of a transferred replica: the first one of a
// pass is the new manifest's, after its transfer and before the publication.
func isReplicaReadback(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, materialReplicaPath+"/") && !strings.HasPrefix(r.URL.Path, materialBatchPath)
}

// vetoLog keeps the error of every pass that closed the member.
type vetoLog struct{ m *vetoMember }

func (h vetoLog) Enabled(context.Context, slog.Level) bool { return true }
func (h vetoLog) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h vetoLog) WithGroup(string) slog.Handler            { return h }
func (h vetoLog) Handle(_ context.Context, record slog.Record) error {
	if record.Message != "cluster material replication pending" {
		return nil
	}
	record.Attrs(func(attr slog.Attr) bool {
		if err, ok := attr.Value.Any().(error); ok && attr.Key == "err" {
			h.m.mu.Lock()
			h.m.failures = append(h.m.failures, err)
			h.m.mu.Unlock()
		}
		return true
	})
	return nil
}
