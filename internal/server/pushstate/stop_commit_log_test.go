package pushstate

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store/pstate"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// A commit of pushed state that a stopping member gave up is what a stop
// without a majority is expected to do (ADR 0112 decision 9): it is logged
// as a warning, not as an error. Any other failed commit stays an error.
// Either way the push is refused and what the tick carried is written by the
// next commit that succeeds.
func TestACommitGivenUpByTheStopIsNotLoggedAsAnError(t *testing.T) {
	for _, c := range []struct {
		name      string
		err       error
		wantLevel string
	}{
		{"given up by the stop", fmt.Errorf("%w: no database leader before the stop deadline", pstate.ErrMemberStopping), "WARN"},
		{"any other failure", errors.New("disk I/O error"), "ERROR"},
	} {
		t.Run(c.name, func(t *testing.T) {
			logged := &lockedBuffer{}
			st := openStore(t, "")
			h := newHarness(t, st, newFakeClock("2026-12-01T00:00:00Z"), func(cfg *Config) {
				cfg.Log = slog.New(slog.NewTextHandler(logged, nil))
			}).load().run()
			// The term's first commit is the writer's own (version markers,
			// down records) and would take the injected failure instead of
			// the push: let a push go through first, so the next commit is
			// the one under test.
			h.push(pusherOf(acmeOps, "push:node_holds"), extapi.KindNodeHolds, 1, opsHolds)
			logged.Reset()

			st.failWith.Store(&c.err)
			st.failWrites.Store(1)
			if _, w := h.try(pusherOf(acmeAuthority), extapi.KindAvailability, 1, backupFull); w == nil {
				t.Fatal("a push whose commit failed was acknowledged")
			}
			lines := logged.String()
			if got := strings.Count(lines, "level="+c.wantLevel); got != 1 {
				t.Fatalf("%d %s records, want 1:\n%s", got, c.wantLevel, lines)
			}
			if c.wantLevel == "WARN" && (strings.Contains(lines, "level=ERROR") || !strings.Contains(lines, "code="+messages.ErrorPluginStateNotSaved)) {
				t.Fatalf("a commit the stop gave up was logged as an error, or without the code of its refusal:\n%s", lines)
			}
			// Nothing of the failed tick is lost to the next commit.
			h.push(pusherOf(acmeAuthority), extapi.KindAvailability, 1, backupFull)
		})
	}
}

// lockedBuffer is a log sink the writer's goroutine writes while the test
// reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *lockedBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}
