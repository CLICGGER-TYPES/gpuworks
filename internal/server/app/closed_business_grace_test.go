//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// graceGeneration is an installed business generation that says when it is
// told to stop.
type graceGeneration struct {
	heldBusinessGeneration
	once    sync.Once
	stopped chan struct{}
}

func (g *graceGeneration) BeginStop() {
	g.heldBusinessGeneration.BeginStop()
	g.once.Do(func() { close(g.stopped) })
}

// graceMember is a closed member with an installed generation, a store whose
// business writes are open, and a material proof whose clock and answers the
// test sets. The proof and the barrier are wired as a closed member wires
// them (startClosedMaterialEligibility, newJournalledMaterialEligibility,
// installClosedBusinessWriteBarrier): the proof's invalidation closes
// admission, its outcome resumes the member, the barrier asks the proof.
type graceMember struct {
	app        *App
	generation *graceGeneration
	proof      *materialEligibility
	clock      *graceClock
	answer     atomic.Pointer[proofAnswer]
	key        store.SettingKey
	log        *syncBuffer
}

func newGraceMember(t *testing.T) *graceMember {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "grace.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	m := &graceMember{generation: &graceGeneration{heldBusinessGeneration: heldBusinessGeneration{done: make(chan struct{})}, stopped: make(chan struct{})},
		clock: &graceClock{now: time.Unix(1_700_000_000, 0)}, key: store.SettingKey("test.grace"), log: &syncBuffer{}}
	m.app = &App{store: st, log: slog.New(slog.NewTextHandler(m.log, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	m.answer.Store(&proofAnswer{ready: true})
	m.proof = newMaterialEligibility(m.clock.Now, func(context.Context) (bool, error) {
		a := m.answer.Load()
		return a.ready, a.err
	}, time.Hour)
	t.Cleanup(m.proof.Stop)
	m.proof.SetOnInvalidated(m.app.closeBusinessAdmission)
	m.proof.SetOnOutcome(m.app.proofOutcome)
	m.app.materialEligibility = m.proof
	if err := st.InstallBusinessWriteBarrier(func(context.Context) error {
		if !m.proof.Eligible() {
			return store.ErrBusinessWritesClosed
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	m.renew(t, proofAnswer{ready: true})
	if err := st.OpenBusinessWrites(); err != nil {
		t.Fatal(err)
	}
	if err := m.app.retainClosedBusiness(m.generation); err != nil {
		t.Fatal(err)
	}
	return m
}

// expire lets the proof's window pass with no renewal, as a storage stall
// does, and lets the proof notice (its request-path check, which its expiry
// timer also runs).
func (m *graceMember) expire(t *testing.T) {
	t.Helper()
	m.clock.advance(materialEligibilityWindow)
	if m.proof.Eligible() {
		t.Fatal("the proof is still valid after its window")
	}
}

// renew runs one renewal of the proof, which ends on answer.
func (m *graceMember) renew(t *testing.T, answer proofAnswer) {
	t.Helper()
	m.answer.Store(&answer)
	_, _ = m.proof.Reprove(t.Context())
}

func (m *graceMember) write(t *testing.T) error {
	t.Helper()
	return m.app.store.SetBusinessSetting(t.Context(), store.SystemAudit(store.AuditSourceSeed, "tests.prepare"), m.key, `"x"`)
}

// leads is what the controller supervisor of the member's generation sees:
// this member leads the database, unless the grace window holds it.
func (m *graceMember) leads(t *testing.T) bool {
	t.Helper()
	local, err := m.app.proofGrace.leadsUnlessHeld(func(context.Context) (bool, error) { return true, nil })(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return local
}

// A proof that runs out with no verdict keeps the generation (ADR 0109
// decision 9): business writes close at once and the controller is held
// stopped, but the generation is not withdrawn, and an agent's report is
// still stored. The next renewal that succeeds reopens writes and the
// controller for the same generation.
func TestProofExpiryWithoutAVerdictKeepsTheGeneration(t *testing.T) {
	m := newGraceMember(t)
	node, _, err := m.app.store.CreateNodePending("grace-node")
	if err != nil {
		t.Fatal(err)
	}
	m.expire(t)
	if m.generation.Stopping() {
		t.Fatal("a proof expiry with no verdict withdrew the generation")
	}
	if !m.app.proofGrace.Active() {
		t.Fatal("the member is not in its proof-expiry grace window")
	}
	if m.leads(t) {
		t.Fatal("the controller may run in the grace window")
	}
	if err := m.write(t); !errors.Is(err, store.ErrBusinessWritesClosed) {
		t.Fatalf("a business write in the grace window = %v; want closed", err)
	}
	// An agent's report is its node's fact, not business: it does not pass
	// the business write gate and is stored in the window.
	if err := m.app.store.UpdateNodeStatus(node.UUID, proto.NodeStatus{Sys: proto.SysInfo{Hostname: "in-the-grace-window"}}); err != nil {
		t.Fatalf("an agent report in the grace window = %v", err)
	}
	if got, err := m.app.store.NodeByUUID(node.UUID); err != nil || got.Hostname != "in-the-grace-window" {
		t.Fatalf("the agent report was not stored: %+v %v", got, err)
	}

	m.renew(t, proofAnswer{ready: true})
	if m.generation.Stopping() {
		t.Fatal("recovery withdrew the generation")
	}
	if m.app.proofGrace.Active() || !m.leads(t) {
		t.Fatal("recovery left the grace window or the controller hold in place")
	}
	if err := m.write(t); err != nil {
		t.Fatalf("a business write after recovery = %v", err)
	}
	for _, line := range []string{"material proof ran out with no verdict", "business reopened for the same generation"} {
		if !strings.Contains(m.log.String(), line) {
			t.Fatalf("%q was not logged:\n%s", line, m.log)
		}
	}
}

// The same-generation reopen still checks the proof first: an outcome
// reported while the proof is not valid (the generation loop's catch, or an
// attempt that changed nothing) reopens nothing and keeps the window. The
// barrier's refusal is not taken for another suspension.
func TestGraceRecoveryStillChecksEligibility(t *testing.T) {
	m := newGraceMember(t)
	m.expire(t)
	m.app.proofOutcome(true)
	m.app.resumeFromProofGrace()
	if err := m.write(t); !errors.Is(err, store.ErrBusinessWritesClosed) {
		t.Fatalf("a business write after an ineligible reopen = %v; want closed", err)
	}
	if !m.app.proofGrace.Active() || m.leads(t) || m.generation.Stopping() {
		t.Fatal("an ineligible reopen ended the grace window")
	}
}

// A proof that is valid again by the time the window opens (its success
// raced the expiry's close) reopens at once rather than on the next outcome.
func TestGraceOpenedAfterTheProofRecoveredEndsAtOnce(t *testing.T) {
	m := newGraceMember(t)
	m.app.closeBusinessAdmission(closeProofExpired)
	if m.app.proofGrace.Active() || m.generation.Stopping() || !m.leads(t) {
		t.Fatal("a window opened on a valid proof was kept")
	}
	if err := m.write(t); err != nil {
		t.Fatalf("a business write = %v", err)
	}
}

// Anything but a bare expiry ends the grace window as today: the generation
// is withdrawn at once, and a later success reopens nothing.
func TestGraceEndsOnAnyOtherClose(t *testing.T) {
	for _, cause := range []admissionCloseCause{closeProofFailed, closeMemberStopping, closeWriterRefused, closeProofCanceled, closeProofContextEnd, closeProofStopped, closeMaterialPass} {
		t.Run(string(cause), func(t *testing.T) {
			m := newGraceMember(t)
			m.expire(t)
			m.app.closeBusinessAdmission(cause)
			if !m.generation.Stopping() {
				t.Fatalf("%s in the grace window kept the generation", cause)
			}
			if m.app.proofGrace.Active() {
				t.Fatalf("%s left the grace window active", cause)
			}
			m.renew(t, proofAnswer{ready: true})
			if err := m.write(t); !errors.Is(err, store.ErrBusinessWritesClosed) {
				t.Fatalf("a business write after the generation was withdrawn = %v; want closed", err)
			}
		})
	}
	// Outside the grace window, other closes withdraw the generation as today.
	m := newGraceMember(t)
	m.app.closeBusinessAdmission(closeProofFailed)
	if !m.generation.Stopping() || m.app.proofGrace.Active() {
		t.Fatal("a verdict outside the grace window did not withdraw the generation")
	}
}

// An expiry after a verdict is not bare: the proof's owner has a refusal.
func TestExpiryAfterAVerdictWithdrawsTheGeneration(t *testing.T) {
	m := newGraceMember(t)
	m.app.materialEligibility = materials.NewEligibilityRefusal(refusalMemberRevoked, nil)
	m.app.closeBusinessAdmission(closeProofExpired)
	if !m.generation.Stopping() || m.app.proofGrace.Active() {
		t.Fatal("an expiry after a verdict kept the generation")
	}
}

// The window is bounded: with no valid proof inside it, the generation is
// withdrawn as today, and a later success reopens nothing.
func TestGraceWindowRunsOut(t *testing.T) {
	m := newGraceMember(t)
	m.app.proofGrace.window = time.Millisecond
	m.expire(t)
	select {
	case <-m.generation.stopped:
	case <-t.Context().Done():
		t.Fatal("the grace window never ran out")
	}
	// The window ends right after the stop, and says so on its wake.
	for m.app.proofGrace.Active() {
		select {
		case <-m.app.proofGrace.Wake():
		case <-t.Context().Done():
			t.Fatal("the grace window is still active after it ran out")
		}
	}
	m.renew(t, proofAnswer{ready: true})
	if err := m.write(t); !errors.Is(err, store.ErrBusinessWritesClosed) {
		t.Fatalf("a success after the window ran out reopened writes: %v", err)
	}
	if !strings.Contains(m.log.String(), "grace window ran out") {
		t.Fatalf("the end of the window was not logged:\n%s", m.log)
	}
}

// With the generation already stopping there is nothing to keep.
func TestExpiryWithoutAGenerationHasNoGrace(t *testing.T) {
	m := newGraceMember(t)
	m.generation.BeginStop()
	m.expire(t)
	if m.app.proofGrace.Active() {
		t.Fatal("a member whose generation is already stopping entered the grace window")
	}
}

// The generation loop does not withdraw a generation in its grace window,
// and does once the window has ended.
func TestGenerationLoopLeavesTheGraceWindowAlone(t *testing.T) {
	m := newGraceMember(t)
	m.expire(t)
	if m.app.closedBusinessStopWanted(m.generation, false) {
		t.Fatal("the generation loop would withdraw a generation in its grace window")
	}
	m.app.closeBusinessAdmission(closeProofFailed)
	if !m.app.closedBusinessStopWanted(m.generation, false) {
		t.Fatal("the generation loop would keep a generation after its grace window ended")
	}
}

// An inference request admitted before the expiry holds the business write
// gate for as long as it streams. The grace window's reopen does not wait
// for it: the next business write succeeds while it still runs.
func TestGraceReopensWithAnInferenceRequestInFlight(t *testing.T) {
	m := newGraceMember(t)
	streaming, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- m.app.store.WithInferenceRequest(context.Background(), func() error {
			close(streaming)
			<-release
			return nil
		})
	}()
	<-streaming
	m.expire(t)
	if err := m.write(t); !errors.Is(err, store.ErrBusinessWritesClosed) {
		t.Fatalf("a business write in the grace window = %v; want closed", err)
	}
	m.renew(t, proofAnswer{ready: true})
	if m.app.proofGrace.Active() {
		t.Fatal("the stream in flight held the grace window open")
	}
	if err := m.write(t); err != nil {
		t.Fatalf("a business write after recovery, with the stream in flight = %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("the stream admitted before the expiry = %v", err)
	}
}

// graceClock is the proof's clock.
type graceClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *graceClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *graceClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// proofAnswer is what a proof attempt returns.
type proofAnswer struct {
	ready bool
	err   error
}

// loggedClose reports the line closeBusinessAdmission leaves for every close
// that withdraws, with its cause.
func loggedClose(log string, cause admissionCloseCause) bool {
	for line := range strings.SplitSeq(log, "\n") {
		if strings.Contains(line, "closed business admission invalidated") && strings.Contains(line, "caller="+string(cause)) {
			return true
		}
	}
	return false
}

// What the first renewal after a bare expiry ends on decides the window, on
// that one renewal and through the proof's own callbacks:
//   - a refusal of this member, or "not ready": the proof closes admission
//     with closeProofFailed (Reprove's verdict branch), and
//     closeBusinessAdmission ends the window and withdraws the generation at
//     once, its 15 s notwithstanding; proofOutcome plays no part;
//   - a success: the member resumes with the same generation;
//   - no answer: the expiry stays latched, so the member does not resume,
//     and the generation is kept for the rest of the window, which a
//     verdict or the window's end still ends (decisions 9 and 11).
func TestTheRenewalAfterABareExpiryDecidesTheGraceWindow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answer  proofAnswer
		resumed bool
		kept    bool
		refusal string
	}{
		{name: "refused", answer: proofAnswer{err: &store.ClusterAdmissionRefusal{Key: "member-key"}}, refusal: refusalMemberRevoked},
		{name: "not ready", answer: proofAnswer{}},
		{name: "proved", answer: proofAnswer{ready: true}, resumed: true},
		{name: "no answer", answer: proofAnswer{err: fmt.Errorf("grant: %w", context.DeadlineExceeded)}, kept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newGraceMember(t)
			m.expire(t)
			if !m.app.proofGrace.Active() || m.generation.Stopping() {
				t.Fatal("the bare expiry did not open the grace window")
			}
			m.renew(t, tc.answer)
			if tc.kept {
				if !m.app.proofGrace.Active() || m.generation.Stopping() {
					t.Fatal("a renewal without an answer ended the grace window")
				}
				if err := m.write(t); err == nil {
					t.Fatal("a business write after a renewal without an answer was let through")
				}
				if loggedClose(m.log.String(), closeProofFailed) {
					t.Fatalf("a renewal without an answer closed as %s:\n%s", closeProofFailed, m.log)
				}
				// The window still ends on the next success.
				m.renew(t, proofAnswer{ready: true})
				if m.app.proofGrace.Active() || m.generation.Stopping() {
					t.Fatal("a success after a renewal without an answer did not resume the generation")
				}
				if err := m.write(t); err != nil {
					t.Fatalf("a business write after the success = %v", err)
				}
				return
			}
			if m.app.proofGrace.Active() {
				t.Fatal("the renewal left the grace window open")
			}
			if tc.resumed {
				if m.generation.Stopping() {
					t.Fatal("the renewal withdrew the generation")
				}
				if err := m.write(t); err != nil {
					t.Fatalf("a business write right after the renewal = %v", err)
				}
				return
			}
			if !m.generation.Stopping() {
				t.Fatal("a verdict in the grace window kept the generation")
			}
			if got := m.proof.RefusedAs(); got != tc.refusal {
				t.Fatalf("the proof's refusal = %q, want %q", got, tc.refusal)
			}
			if !loggedClose(m.log.String(), closeProofFailed) {
				t.Fatalf("the withdrawal did not come through %s:\n%s", closeProofFailed, m.log)
			}
		})
	}
}

// GWKS-1117: when a renewal inside a live proof window gets a negative verdict
// (not ready or an unclassified error, not a database refusal), admission stays
// open until the earlier deadline, and when that deadline runs out the member
// closes with closeProofFailed, opens no grace window, withdraws the
// generation, and answers readyz and business requests with proof_missing.
// Only an expiry without any negative verdict inside the window opens the grace
// window and answers proof_expired (ADR 0109 decision 9).
func TestExpiryAfterNegativeVerdictInWindowSkipsGraceAndAnswersProofMissing(t *testing.T) {
	gateFor := func(m *graceMember) *businessHandlerGate {
		gate := newBusinessHandlerGate()
		gate.requireMaterialEligibility()
		gate.setMaterialEligibility(m.proof)
		gate.grace = &m.app.proofGrace
		gate.setBusinessHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		return gate
	}
	checkRefusal := func(t *testing.T, gate *businessHandlerGate, want string) {
		t.Helper()
		for _, path := range []string{"/api/v1/readyz", "/api/v1/nodes"} {
			rec := httptest.NewRecorder()
			gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s: status = %d, want 503", path, rec.Code)
			}
			if got := rec.Header().Get(businessRefusalHeader); got != want {
				t.Fatalf("%s: refusal = %q, want %q", path, got, want)
			}
		}
	}

	for _, tc := range []struct {
		name   string
		answer proofAnswer
	}{
		{name: "not ready", answer: proofAnswer{ready: false}},
		{name: "unclassified error", answer: proofAnswer{err: errors.New("peer digest mismatch")}},
	} {
		t.Run("negative verdict/"+tc.name, func(t *testing.T) {
			m := newGraceMember(t)
			gate := gateFor(m)
			// Negative verdict inside the live window keeps the earlier deadline.
			m.renew(t, tc.answer)
			if !m.proof.Eligible() || m.generation.Stopping() || m.app.proofGrace.Active() {
				t.Fatal("a negative verdict inside the live window closed admission early")
			}
			// When the earlier deadline expires, close as closeProofFailed with
			// no grace window and answer readyz and business with proof_missing.
			m.clock.advance(materialEligibilityWindow)
			checkRefusal(t, gate, refusalProofMissing)
			if m.app.proofGrace.Active() {
				t.Fatal("expiry after a negative verdict opened the grace window")
			}
			if !m.generation.Stopping() {
				t.Fatal("expiry after a negative verdict kept the generation")
			}
			if !loggedClose(m.log.String(), closeProofFailed) {
				t.Fatalf("expiry after a negative verdict did not close as %s:\n%s", closeProofFailed, m.log)
			}
			if loggedClose(m.log.String(), closeProofExpired) {
				t.Fatalf("expiry after a negative verdict closed as %s:\n%s", closeProofExpired, m.log)
			}
			// A subsequent renewal without an answer cannot open grace either.
			m.renew(t, proofAnswer{err: fmt.Errorf("grant: %w", context.DeadlineExceeded)})
			if m.app.proofGrace.Active() {
				t.Fatal("a later unanswered renewal opened the grace window after a negative verdict")
			}
			if m.app.enterProofGrace() {
				t.Fatal("enterProofGrace accepted a member whose proof saw a negative verdict")
			}
			checkRefusal(t, gate, refusalProofMissing)
		})
	}

	t.Run("no answer in window enters grace and answers proof_expired", func(t *testing.T) {
		m := newGraceMember(t)
		gate := gateFor(m)
		// Renewal with no answer inside the live window records no verdict.
		m.renew(t, proofAnswer{err: fmt.Errorf("grant: %w", context.DeadlineExceeded)})
		if !m.proof.Eligible() || m.generation.Stopping() || m.app.proofGrace.Active() {
			t.Fatal("an unanswered renewal inside the live window closed admission early")
		}
		m.clock.advance(materialEligibilityWindow)
		checkRefusal(t, gate, refusalProofExpired)
		if !m.app.proofGrace.Active() {
			t.Fatal("bare expiry after no-answer renewal did not open the grace window")
		}
		if m.generation.Stopping() {
			t.Fatal("bare expiry after no-answer renewal withdrew the generation")
		}
		if loggedClose(m.log.String(), closeProofFailed) {
			t.Fatalf("bare expiry closed as %s:\n%s", closeProofFailed, m.log)
		}
	})

	t.Run("successful renewal clears an earlier negative verdict", func(t *testing.T) {
		m := newGraceMember(t)
		gate := gateFor(m)
		m.renew(t, proofAnswer{ready: false})
		m.renew(t, proofAnswer{ready: true})
		m.clock.advance(materialEligibilityWindow)
		checkRefusal(t, gate, refusalProofExpired)
		if !m.app.proofGrace.Active() || m.generation.Stopping() {
			t.Fatal("a successful renewal did not clear the earlier negative verdict before a bare expiry")
		}
	})
}
