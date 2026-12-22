//go:build linux && dqlite

package app

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// A renewal in flight when the proof ran out, which then outlives its own
// window inside the grace window without an answer, is the expiry once more:
// it keeps the generation, as the same renewal does when its result arrives
// first (ADR 0109 decision 11). The proof's own timer closes here before the
// result: prove holds its result until that close is seen.
func TestARenewalThatOutlivesItsWindowInTheGraceWindowKeepsTheGeneration(t *testing.T) {
	m := newGraceMember(t)
	m.app.proofGrace.window = time.Hour
	// The shortest window the timing allows (the margin plus one grant
	// timeout), so the proof's real timer fires within the test.
	m.proof.SetProofTiming(materialProofTiming{})
	closed := make(chan admissionCloseCause, 4)
	m.proof.SetOnInvalidated(func(cause admissionCloseCause) {
		m.app.closeBusinessAdmission(cause)
		closed <- cause
	})
	m.expire(t)
	if !m.app.proofGrace.Active() || m.generation.Stopping() {
		t.Fatal("the bare expiry did not open the grace window")
	}
	if got := <-closed; got != closeProofExpired {
		t.Fatalf("the expiry closed as %s, want %s", got, closeProofExpired)
	}
	answer := m.proof.Prove()
	m.proof.SetProve(func(ctx context.Context) (bool, error) {
		<-ctx.Done()
		select {
		case <-closed:
		case <-time.After(10 * time.Second):
			t.Error("the proof's timer did not close admission")
		}
		return false, fmt.Errorf("grant: %w", ctx.Err())
	})
	m.renew(t, proofAnswer{})
	if !m.app.proofGrace.Active() || m.generation.Stopping() {
		t.Fatalf("a renewal that outlived its window withdrew the generation:\n%s", m.log)
	}
	if loggedClose(m.log.String(), closeProofContextEnd) {
		t.Fatalf("a renewal that outlived its window closed as %s:\n%s", closeProofContextEnd, m.log)
	}
	if err := m.write(t); err == nil {
		t.Fatal("a business write in the grace window was let through")
	}
	m.proof.SetProve(answer)
	m.renew(t, proofAnswer{ready: true})
	if m.app.proofGrace.Active() || m.generation.Stopping() {
		t.Fatal("a success after the outlived renewal did not resume the generation")
	}
	if err := m.write(t); err != nil {
		t.Fatalf("a business write after the success = %v", err)
	}
}
