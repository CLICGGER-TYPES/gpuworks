//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// materialSyncMembers keeps, per fixture member, the App state its
// replication loop keeps across passes: the completion's last wanted set,
// its derived keys and its cleanup's sightings.
type materialSyncMembers struct {
	apps []*App
}

// memberApp answers member i's App, made on first use with the member's
// data directory, store and holder routes.
func (f *candidateGrantFixture) memberApp(members *materialSyncMembers, i int) *App {
	for len(members.apps) <= i {
		members.apps = append(members.apps, nil)
	}
	if members.apps[i] == nil {
		a := &App{cfg: Config{DataDir: f.bundles[i].dataDir}, store: f.stores[i], log: enrollmentNativeLog()}
		a.materials.Holders.Store(f.receivers[i].Holders())
		members.apps[i] = a
	}
	return members.apps[i]
}

// fullSync runs member i's full sync as its replication loop does (ADR 0148
// decisions 1 and 4): it completes the member's data-class files from the
// rows, fetching what it lacks from the members that hold it, cleans up and
// opens its holder routes, then runs the member's trust-root pass. It
// answers the pass's error; the completion never fails it.
func (f *candidateGrantFixture) fullSync(t *testing.T, ctx context.Context, members *materialSyncMembers, i int) error {
	t.Helper()
	// The loop records the members it read before anything of the pass
	// asks another member, so its holder routes take the other members as
	// members, not as joiners within their window (ADR 0148 decision 1).
	_, _, _, current, err := materialSenderMembers(ctx, f.stores[i], f.bundles[i])
	if err != nil {
		return err
	}
	f.receivers[i].Holders().ObserveMembers(current.Authorized())
	f.memberApp(members, i).completeMaterialsLogged(ctx, f.bundles[i], f.databases[i].ID)
	return replicateRequiredMaterials(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], "", true, enrollmentNativeLog())
}

// syncUntil runs full syncs of every member, round after round, until done
// answers true after a round or rounds rounds have run, and answers how many
// rounds it took, 0 when done never held. A pass that would close its member
// fails the test.
func (f *candidateGrantFixture) syncUntil(t *testing.T, ctx context.Context, members *materialSyncMembers, rounds int, done func() bool) int {
	t.Helper()
	for round := 1; round <= rounds; round++ {
		for i := range f.bundles {
			if err := f.fullSync(t, ctx, members, i); err != nil {
				if materialReplicationFailureInvalidates(err) {
					t.Fatalf("round %d: member %d's full sync would close it: %v", round, i, err)
				}
				t.Logf("round %d: member %d's full sync did not finish, which closes nothing: %v", round, i, err)
			}
		}
		if done() {
			return round
		}
	}
	return 0
}

// followersFetch runs the full syncs of every member but member 0, whose
// replication loop the test runs, every half second until each of them
// holds body at rel below its data directory. It fails the test, with
// state's account of member 0, when the context ends first or a full sync
// would close its member.
func (f *candidateGrantFixture) followersFetch(t *testing.T, ctx context.Context, members *materialSyncMembers, rel string, body []byte, state func() string) {
	t.Helper()
	for {
		held := true
		for i := 1; i < len(f.bundles); i++ {
			if err := f.fullSync(t, ctx, members, i); err != nil && materialReplicationFailureInvalidates(err) {
				t.Fatalf("member %d's full sync would close it: %v", i, err)
			}
			got, err := os.ReadFile(filepath.Join(f.bundles[i].dataDir, rel))
			held = held && err == nil && bytes.Equal(got, body)
		}
		if held {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the other members did not fetch %s (%s)", rel, state())
		case <-time.After(500 * time.Millisecond):
		}
	}
}
