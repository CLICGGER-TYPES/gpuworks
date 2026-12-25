//go:build linux && dqlite

package materials

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"testing"

	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// checkpointBusyFixture has the shape the native connection gives a
// statement refused past its wait limit (cluster/checkpoint_busy_linux.go,
// checkpointBusyError): CLUSTER_DATABASE_CHECKPOINT_BUSY wrapping the
// gateway's refusal.
func checkpointBusyFixture() error {
	refusal := dqlitedriver.Error{Code: 5, Message: "checkpoint in progress"}
	return messages.WrapProductError(messages.ErrorClusterDatabaseCheckpointBusy,
		"the database leader refused EXEC 4 times over 1500 ms while its write-ahead log checkpoint was in progress; the statement did not run, try again",
		map[string]any{"statement": "EXEC", "attempts": 4, "waited_ms": int64(1500)},
		refusal)
}

func TestNativeMaterialCheckpointRequiresExactSingleCause(t *testing.T) {
	busy := checkpointBusyFixture()
	refusal := dqlitedriver.Error{Code: 5, Message: "checkpoint in progress"}
	// A wait whose context ended: the native connection answers the
	// context's error beside the last refusal, without the code
	// (cluster/checkpoint_busy_linux.go, sendPastCheckpoint). The store
	// returns it as it is, under a grant's own deadline.
	waitEnded := func(cause error) error {
		return fmt.Errorf("grant membership: %w", fmt.Errorf("%w (the database leader was refusing EXEC for a checkpoint: %w)", cause, refusal))
	}
	for _, tc := range []struct {
		name string
		err  error
		// contention is the matcher's answer; invalidates is the worker's.
		contention, invalidates bool
	}{
		{"exact", busy, true, false},
		{"single wrapper", fmt.Errorf("grant: %w", busy), true, false},
		{"reachability wrapper", fmt.Errorf("%w; database fixture accepted a TCP connection", fmt.Errorf("grant: %w", busy)), true, false},
		{"raw refusal", refusal, true, false},
		{"wrapped raw refusal", fmt.Errorf("grant: %w", refusal), true, false},
		// The refusal never ran a statement: a grant's deadline that ended
		// while the connection waited out a checkpoint is no finding.
		{"wait ended by a deadline", waitEnded(context.DeadlineExceeded), false, false},
		// A cancellation closes on its own, as it does without a refusal.
		{"wait ended by a cancellation", waitEnded(context.Canceled), false, true},
		{"other BUSY", dqlitedriver.Error{Code: 5, Message: "database is locked"}, false, true},
		{"extended BUSY", dqlitedriver.Error{Code: 517, Message: refusal.Message}, false, true},
		{"LOCKED", dqlitedriver.Error{Code: 6, Message: refusal.Message}, false, true},
		{"case changed", dqlitedriver.Error{Code: 5, Message: "Checkpoint in progress"}, false, true},
		{"extra text", dqlitedriver.Error{Code: 5, Message: "checkpoint in progress "}, false, true},
		{"untyped", errors.New(busy.Error()), false, true},
		{"other product code", messages.WrapProductError(messages.ErrorMaterialManifestNotReceived, "other", nil, errors.New("material bytes differ")), false, true},
		{"one cause join", errors.Join(busy), false, false},
		{"unavailable peer join", errors.Join(busy, unavailableAuthorization()), false, false},
		{"integrity join", errors.Join(busy, errors.New("material bytes differ")), false, true},
		{"unknown commit join", errors.Join(busy, driver.ErrBadConn), false, false},
		{"canceled join", errors.Join(busy, context.Canceled), false, true},
		{"wrapped integrity join", fmt.Errorf("peer: %w", errors.Join(busy, errors.New("manifest changed"))), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := materialCheckpointContention(tc.err); got != tc.contention {
				t.Fatalf("checkpoint contention=%v want=%v", got, tc.contention)
			}
			// A join closes through any branch that would close on its own;
			// checkpoint, unavailable peers and a commit of unknown outcome
			// alone never close admission.
			if got := ReplicationFailureInvalidates(tc.err); got != tc.invalidates {
				t.Fatalf("worker invalidates=%v want=%v", got, tc.invalidates)
			}
			if PeerUnreachable(tc.err) {
				t.Fatal("SQL checkpoint was misclassified as an unavailable peer")
			}
		})
	}
}
