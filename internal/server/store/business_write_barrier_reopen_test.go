package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// A suspension that a proof-expiry grace window holds (ADR 0109 decision 9)
// reopens for the same generation even while transactions admitted before
// it are still in flight; a later suspension, or an ineligible member,
// keeps it closed. The cross-generation open still waits for the drain.
func TestBusinessWritesReopenWithinTheSameSuspension(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "reopen.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	notEligible := errors.New("member has no material proof")
	var refuse error
	if err := st.InstallBusinessWriteBarrier(func(context.Context) error { return refuse }); err != nil {
		t.Fatal(err)
	}
	if err := st.OpenBusinessWrites(); err != nil {
		t.Fatal(err)
	}
	key := SettingKey("test.reopen")

	// An inference request admitted before the suspension stays in flight:
	// it holds the barrier for as long as it streams, with no database
	// transaction open.
	inFlight, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- st.WithInferenceRequest(context.Background(), func() error {
			close(inFlight)
			<-release
			return nil
		})
	}()
	<-inFlight

	suspended := st.SuspendBusinessWritesForReopen()
	if err := st.SetBusinessSetting(t.Context(), testAudit(), key, `"suspended"`); !errors.Is(err, ErrBusinessWritesClosed) {
		t.Fatalf("a write during the suspension = %v; want closed", err)
	}
	if err := st.OpenBusinessWrites(); err == nil {
		t.Fatal("the cross-generation open did not wait for the request in flight")
	}

	refuse = notEligible
	if err := st.ReopenBusinessWrites(suspended); !errors.Is(err, notEligible) {
		t.Fatalf("reopen while ineligible = %v; want the eligibility error", err)
	}
	if err := st.SetBusinessSetting(t.Context(), testAudit(), key, `"ineligible"`); !errors.Is(err, ErrBusinessWritesClosed) {
		t.Fatalf("a write after a refused reopen = %v; want closed", err)
	}

	refuse = nil
	if err := st.ReopenBusinessWrites(suspended); err != nil {
		t.Fatalf("reopen of the same suspension with a request in flight = %v", err)
	}
	if err := st.SetBusinessSetting(t.Context(), testAudit(), key, `"reopened"`); err != nil {
		t.Fatalf("a write after the reopen = %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("the inference request admitted before the suspension = %v", err)
	}

	// A suspension after the one the grace window holds wins.
	first := st.SuspendBusinessWritesForReopen()
	st.SuspendBusinessWrites()
	if err := st.ReopenBusinessWrites(first); !errors.Is(err, ErrBusinessWritesResuspended) {
		t.Fatalf("reopen across a later suspension = %v; want closed", err)
	}
	if err := st.SetBusinessSetting(t.Context(), testAudit(), key, `"after a later suspension"`); !errors.Is(err, ErrBusinessWritesClosed) {
		t.Fatalf("a write after a refused reopen = %v; want closed", err)
	}
}

// A store without a barrier has nothing to reopen.
func TestBusinessWritesReopenWithoutABarrier(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "plain.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.ReopenBusinessWrites(st.SuspendBusinessWritesForReopen()); err != nil {
		t.Fatalf("reopen on a single server = %v", err)
	}
}
