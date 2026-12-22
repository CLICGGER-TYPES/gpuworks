//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-1076: a joining member's listener serves before any App or
// replication loop exists, so the join session opens its holder routes
// itself, through the same opening as the App. A derivation that fails
// leaves the routes closed, is logged with its attempt and is tried again
// after a wait that doubles up to a bound; the routes open once one
// succeeds, and count the members it read as members (ADR 0148 decision 1).
//
//	go test -tags dqlite,linux -count=1 -run TestJoinMaterialHoldersRetryAFailedDerivationUntilTheyOpen ./internal/server/app
func TestJoinMaterialHoldersRetryAFailedDerivationUntilTheyOpen(t *testing.T) {
	f := newHolderGateFixture(t)
	f.receiver.SetHolders(new(materialHolders))
	handler := f.routes()
	overrideSize := int64(len("holder gate dl/override-agent"))
	closed := func(when string) {
		t.Helper()
		if w := ask(handler, holderRoutes[0], f.seed, f.override, overrideSize); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "not open yet") {
			t.Fatalf("%s: %d %q, want 503 not open yet", when, w.Code, w.Body)
		}
	}
	closed("before the join session's first attempt")

	injected := errors.New("injected derivation failure")
	var reads int
	var logged bytes.Buffer
	var logMu sync.Mutex
	j := joinMaterialHolders{
		Opening: materialHolderOpening{Store: f.st.MaterialRepo(), Completion: new(materialCompletion), DataDir: f.data, Holders: f.receiver.Holders(),
			ClusterID: f.bundle.info.ClusterID, Self: 1,
			Read: func(ctx context.Context, fn func(materialmodel.ReadTx) error) error {
				reads++
				if reads <= 2 {
					// The routes are still closed while the derivation fails.
					closed(fmt.Sprintf("during failed attempt %d", reads))
					return injected
				}
				return f.st.MaterialRepo().WithMaterialReadTx(ctx, fn)
			}},
		Members: func(context.Context) ([]store.ClusterTransportMember, error) {
			return []store.ClusterTransportMember{{ID: 1, KeyFingerprint: f.seedKey}}, nil
		},
		Log:   slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, w: &logged}, nil)),
		First: time.Millisecond, Longest: 2 * time.Millisecond,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if !j.Run(ctx) {
		t.Fatal("the join session's holder routes did not open")
	}
	if reads != 3 {
		t.Fatalf("the derivation ran %d times, want two failures and one success", reads)
	}
	logMu.Lock()
	lines := logged.String()
	logMu.Unlock()
	for _, want := range []string{"attempt=1 retry_in=1ms", "attempt=2 retry_in=2ms"} {
		if !strings.Contains(lines, want) || strings.Count(lines, "injected derivation failure") != 2 {
			t.Fatalf("the failed attempts were not logged with their attempt, wait and error (%q):\n%s", want, lines)
		}
	}
	// The seed is a database member long past any join deadline: it reads
	// because the session recorded the members it read.
	if w := ask(handler, holderRoutes[0], f.seed, f.override, overrideSize); w.Code != http.StatusOK || w.Body.String() != "holder gate dl/override-agent" {
		t.Fatalf("the seed's read once the join session's routes opened: %d %q", w.Code, w.Body)
	}
}

// GWKS-1076: the join session's attempts end with its context, and the
// routes stay closed when none succeeded.
//
//	go test -tags dqlite,linux -count=1 -run TestJoinMaterialHoldersStopWithTheSession ./internal/server/app
func TestJoinMaterialHoldersStopWithTheSession(t *testing.T) {
	f := newHolderGateFixture(t)
	f.receiver.SetHolders(new(materialHolders))
	ctx, cancel := context.WithCancel(t.Context())
	var attempts int
	j := joinMaterialHolders{
		Opening: materialHolderOpening{Store: f.st.MaterialRepo(), Completion: new(materialCompletion), DataDir: f.data, Holders: f.receiver.Holders(),
			ClusterID: f.bundle.info.ClusterID, Self: 1},
		Members: func(context.Context) ([]store.ClusterTransportMember, error) {
			if attempts++; attempts == 3 {
				cancel()
			}
			return nil, errors.New("injected membership failure")
		},
		Log:   slog.New(slog.DiscardHandler),
		First: time.Millisecond, Longest: time.Millisecond,
	}
	done := make(chan bool, 1)
	go func() { done <- j.Run(ctx) }()
	select {
	case opened := <-done:
		if opened {
			t.Fatal("the routes opened although every attempt failed")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the attempts did not end with the session's context")
	}
	if attempts != 3 || f.receiver.Holders().Opened() {
		t.Fatalf("after the session ended: %d attempts, open %v", attempts, f.receiver.Holders().Opened())
	}
}
