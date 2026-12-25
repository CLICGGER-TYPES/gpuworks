//go:build linux && dqlite

package app

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"io/fs"
	"os"
	"syscall"
	"testing"
	"time"

	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// setupClusterDBTransient classifies transient cluster database errors
// (dropped leader connection, election in flight, writer busy, or interrupted
// statement) that an idempotent fixture setup step may retry while newly
// promoted voters finish settling (GWKS-1217). Real refusals, cancellation,
// file errors, missing rows, and unknown errors stay verdicts and fail at once.
var setupClusterDBTransient = store.AnswerPolicy{
	NoAnswer: store.CauseWriterBusy | store.CauseInterrupted | store.CauseNoLeader |
		store.CauseObservationTimeout | store.CauseBadConn |
		store.CauseEOF | store.CauseUnexpectedEOF | store.CauseLostConnection,
	UnlessFile: store.CauseLostConnection,
	Verdict:    store.CauseCanceled | store.CauseRefused | store.CausePhaseChanged | store.CauseNoRow,
	Joined:     store.EveryBranchAlone,
}.Also(func(err error) bool {
	return errors.Is(err, sql.ErrConnDone)
})

const (
	setupClusterDBAttempts = 20
	setupClusterDBPause    = 250 * time.Millisecond
)

// waitForAllVoters waits until every member in databases can reach the leader
// and observes all members promoted to voters.
func waitForAllVoters(t *testing.T, ctx context.Context, databases []*cluster.Database) {
	t.Helper()
	want := len(databases)
	var lastMembers []cluster.Member
	var lastErr error
	for {
		allReady := true
		for _, db := range databases {
			members, err := db.Members(ctx)
			lastMembers, lastErr = members, err
			if err != nil || len(members) != want {
				allReady = false
				break
			}
			voters := 0
			for _, m := range members {
				if m.Role == "voter" {
					voters++
				}
			}
			if voters != want {
				allReady = false
				break
			}
		}
		if allReady {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the %d members did not all observe %d voters (last members %+v, last error %v): %v", want, want, lastMembers, lastErr, ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// retryClusterSetup retries an idempotent cluster-fixture setup step when it
// hits a transient database connection loss or election
// (setupClusterDBTransient). Non-transient errors fail immediately.
func retryClusterSetup(t *testing.T, ctx context.Context, what string, do func() error) {
	t.Helper()
	for attempt := 1; ; attempt++ {
		err := do()
		if err == nil {
			return
		}
		if !setupClusterDBTransient.Unanswered(err) || attempt == setupClusterDBAttempts {
			t.Fatal(err)
		}
		t.Logf("%s, try %d: transient cluster database error, retrying: %v", what, attempt, err)
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(setupClusterDBPause):
		}
	}
}

// publishSetupManifests runs each member's first material pass, the setup
// of a test that starts from published manifests. While the fixture
// promotes its members to voters, the leader can stall or step down long
// enough that a receiver's check stops before a verdict or a cluster DB
// statement loses its connection; the loop's next pass completes it, so
// setup retries such answers, and nothing else (GWKS-860, GWKS-1217).
func publishSetupManifests(t *testing.T, members int, pass func(i int) error) {
	t.Helper()
	const maxTries = 6
	for i := range members {
		var err error
		for try := 1; try <= maxTries; try++ {
			if err = pass(i); err == nil || !setupPublicationUnanswered(err) {
				break
			}
			t.Logf("initial publication of member %d, try %d: no verdict, retrying: %v", i, try, err)
			if try < maxTries {
				select {
				case <-t.Context().Done():
					t.Fatalf("initial publication of member %d: %v", i, t.Context().Err())
				case <-time.After(setupClusterDBPause):
				}
			}
		}
		if err != nil {
			t.Fatalf("initial publication of member %d: %v", i, err)
		}
	}
}

// setupPublicationUnanswered reports a setup pass that ended without a
// verdict: a receiver answered MATERIAL_MANIFEST_INTERRUPTED, or refused
// before it inspected anything, or the pass found too few members verified
// because members answered so, or a cluster database statement lost its
// connection during voter stabilization. A refusal about bytes, identity or
// the manifest is a verdict and fails the test at once.
func setupPublicationUnanswered(err error) bool {
	return materialManifestRefusalCode(err) == messages.ErrorMaterialManifestInterrupted ||
		peerUnreachable(err) ||
		errors.Is(err, store.ErrMaterialManifestNoMajority) ||
		setupClusterDBTransient.Unanswered(err)
}

func TestSetupClusterDBTransientPolicy(t *testing.T) {
	transient := []struct {
		name string
		err  error
	}{
		{"raw bad connection", driver.ErrBadConn},
		{"write outcome unknown wrapping bad connection", messages.WrapProductError(messages.ErrorClusterWriteOutcomeUnknown, "lost", nil, driver.ErrBadConn)},
		{"leader changing wrapping no leader", messages.Retryable(messages.ErrorClusterLeaderChanging, time.Second, nil, "changing").Wrapping(dqlitedriver.ErrNoAvailableLeader)},
		{"sql conn done", sql.ErrConnDone},
		{"eof", io.EOF},
		{"joined transient branches", errors.Join(driver.ErrBadConn, io.EOF)},
	}
	for _, tc := range transient {
		if !setupClusterDBTransient.Unanswered(tc.err) {
			t.Errorf("%s (%v): Unanswered = false, want true", tc.name, tc.err)
		}
	}
	verdicts := []struct {
		name string
		err  error
	}{
		{"canceled", context.Canceled},
		{"admission rejected", store.ErrClusterAdmissionRejected},
		{"identity conflict", store.ErrClusterIdentityConflict},
		{"maintenance phase changed", store.ErrMaintenancePhaseChanged},
		{"record not found", gorm.ErrRecordNotFound},
		{"file permission error", &fs.PathError{Op: "open", Path: "/tmp/x", Err: os.ErrPermission}},
		{"file broken pipe error", &fs.PathError{Op: "write", Path: "/tmp/x", Err: syscall.EPIPE}},
		{"unknown error", errors.New("unexpected schema error")},
		{"joined transient and unknown", errors.Join(driver.ErrBadConn, errors.New("unexpected schema error"))},
	}
	for _, tc := range verdicts {
		if setupClusterDBTransient.Unanswered(tc.err) {
			t.Errorf("%s (%v): Unanswered = true, want false", tc.name, tc.err)
		}
	}
	attempts := 0
	retryClusterSetup(t, t.Context(), "transient retry", func() error {
		attempts++
		if attempts < 2 {
			return messages.WrapProductError(messages.ErrorClusterWriteOutcomeUnknown, "lost", nil, driver.ErrBadConn)
		}
		return nil
	})
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}
