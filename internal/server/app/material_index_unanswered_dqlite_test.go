//go:build linux && dqlite

package app

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-861 on three native members. A receiver that has made a transfer's
// bytes durable and then cannot write their index row because its database
// gives no answer (as during a stall) reached no verdict on the bytes. It
// used to answer an unlabelled 503, which the source took as a verdict: the
// pass failed and, in production, closed the source (material_replication_pass).
// Now the refusal says it reached no verdict, the source takes that member as
// unavailable for the pass, and it publishes on the others. A failure that is
// not a lost answer still refuses unlabelled, a verdict that fails the pass.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags dqlite,nosqlite3 -count=1 \
//	  -run TestNativeAnUnansweredIndexWriteIsNoVerdict ./internal/server/app
func TestNativeAnUnansweredIndexWriteIsNoVerdict(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Second)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	pass := func() error {
		return replicateRequiredMaterials(ctx, f.bundles[0].dataDir, f.stores[0], f.bundles[0], "", true, enrollmentNativeLog())
	}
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

	// Member 1's index write of a replica fails with fail, on its own store,
	// which its receiver writes through.
	// The injected error, behind a typed holder: any error shape can be stored.
	var fail atomic.Pointer[error]
	var failed atomic.Int32
	const hook = "test:gwks-861-index-write"
	if err := f.stores[1].DB().Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table != "material_replicas" {
			return
		}
		if err := fail.Load(); err != nil {
			failed.Add(1)
			_ = tx.AddError(*err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.stores[1].DB().Callback().Create().Remove(hook) })

	// newBytes makes member 0 hold bytes no peer has yet: a new agent
	// override, a trust root its next pass pushes. A logo or another data
	// class is fetched by the members that lack it instead (ADR 0148
	// decision 2).
	overrides := 0
	newBytes := func() {
		t.Helper()
		overrides++
		body := []byte("agent override " + string(rune('a'+overrides)))
		if err := os.WriteFile(filepath.Join(f.bundles[0].dataDir, "dl", fmt.Sprintf("gwks-861-%d", overrides)), body, 0600); err != nil {
			t.Fatal(err)
		}
	}

	// The database lost under the write: no verdict.
	lost := error(driver.ErrBadConn)
	fail.Store(&lost)
	newBytes()
	err := pass()
	if failed.Load() == 0 {
		t.Fatal("the pass sent member 1 nothing to index")
	}
	if err != nil && materialReplicationFailureInvalidates(err) {
		t.Fatalf("an unanswered index write on member 1 failed the source's pass as a verdict (would close it): %v", err)
	}

	// Failures that are answers stay verdicts: an unclassified refusal, and
	// the store's own phase change joined with a lost connection (each
	// branch is judged alone, so the answered branch decides).
	for _, answered := range []struct {
		name string
		err  error
	}{
		{"refused row", errors.New("material index constraint rejected the row")},
		{"phase changed beside a lost connection", errors.Join(store.ErrMaintenancePhaseChanged, driver.ErrBadConn)},
	} {
		err := answered.err
		fail.Store(&err)
		failed.Store(0)
		newBytes()
		got := pass()
		if failed.Load() == 0 {
			t.Fatalf("%s: the pass sent member 1 nothing to index", answered.name)
		}
		if got == nil || !materialReplicationFailureInvalidates(got) {
			t.Fatalf("%s: the index write on member 1 did not fail the source's pass as a verdict: %v", answered.name, got)
		}
		if code := materialManifestRefusalCode(got); code == messages.ErrorMaterialManifestInterrupted {
			t.Fatalf("%s: the refusal was labelled %s", answered.name, code)
		}
	}
}
