package diagnostics

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// termForCollections runs m's leadership term (RunTerm) with the
// final-write limit finalWrite, once it holds the term, until the answered
// end is called or the test ends; end waits for RunTerm to return and
// answers how long that took.
func termForCollections(t *testing.T, m *Manager, finalWrite time.Duration) (end func() time.Duration) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.RunTerm(ctx, finalWrite)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !m.inTerm() {
		if time.Now().After(deadline) {
			t.Fatal("the term did not begin")
		}
		time.Sleep(time.Millisecond)
	}
	var once sync.Once
	var took time.Duration
	end = func() time.Duration {
		once.Do(func() {
			start := time.Now()
			cancel()
			<-done
			took = time.Since(start)
		})
		return took
	}
	t.Cleanup(func() { end() })
	return end
}

// stuckSnapshot is a collection's sources whose records read does not come
// back while the store stalls: it waits for its context, the way a read
// through the term's view of the store does, or, with ignoreContext, for
// release alone (a read that is not bound to anything).
type stuckSnapshot struct {
	*fakeSources
	ignoreContext bool
	entered       chan struct{}
	release       chan struct{}
	once          sync.Once
}

func (s *stuckSnapshot) Snapshot(ctx context.Context, scope SnapshotScope) (map[string]any, error) {
	s.once.Do(func() { close(s.entered) })
	if s.ignoreContext {
		<-s.release
		return s.fakeSources.Snapshot(ctx, scope)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.release:
		return s.fakeSources.Snapshot(ctx, scope)
	}
}

func newStuckSnapshot(t *testing.T, ignoreContext bool) *stuckSnapshot {
	logFile := filepath.Join(t.TempDir(), "server.log")
	_ = os.WriteFile(logFile, nil, 0o600)
	return &stuckSnapshot{fakeSources: &fakeSources{logFile: logFile}, ignoreContext: ignoreContext,
		entered: make(chan struct{}), release: make(chan struct{})}
}

// A collection asked for as the leader steps down (GWKS-1024) ends with the
// term it ran in: within the final-write limit it reads failed with
// DIAGNOSTICS_COLLECTION_TERM_ENDED, keeps no archive, and frees the way for
// a new collection in the next term; between terms none starts. A source
// that does not stop on its context does not hold it longer, and what the
// build finishes after that is dropped.
//
//	go test ./internal/server/diagnostics -count=1 -run '^TestACollectionEndsWithItsTermAndSaysSo$'
func TestACollectionEndsWithItsTermAndSaysSo(t *testing.T) {
	const finalWrite = 300 * time.Millisecond
	for _, tc := range []struct {
		name          string
		ignoreContext bool
	}{{"a source that stops on its context", false}, {"a source that does not", true}} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, _ := newManager(t)
			src := newStuckSnapshot(t, tc.ignoreContext)
			m.SetSources(src)
			end := termForCollections(t, m, finalWrite)
			b, err := m.StartBundle(context.Background(), BundleRequest{RequestedBy: "admin"})
			if err != nil {
				t.Fatal(err)
			}
			<-src.entered
			// The term's end returns only after the collection's last
			// write, so the terminal state is on disk once it has: within
			// the final-write limit and a scheduling margin, not merely
			// "no longer running" at some later time.
			ended := time.Now()
			if took := end(); took > finalWrite+time.Second {
				t.Fatalf("the term took %s to end; the final-write limit is %s", took, finalWrite)
			}
			got, ok := m.Bundle(b.ID)
			if !ok || got.State != "failed" || got.Code != messages.ErrorDiagnosticsCollectionTermEnded || got.Error == "" || got.FinishedAt == nil {
				t.Fatalf("after the term ended the collection reads %+v", got)
			}
			if at := got.FinishedAt.Sub(ended); at < 0 || at > finalWrite+time.Second {
				t.Fatalf("the collection was recorded as ended %s after its term ended; the final-write limit is %s", at, finalWrite)
			}
			if _, err := os.Stat(m.bundleArchive(b.ID)); !os.IsNotExist(err) {
				t.Fatalf("an archive is kept for a collection its term stopped: %v", err)
			}
			if _, err := m.StartBundle(context.Background(), BundleRequest{RequestedBy: "admin"}); productCode(err) != messages.ErrorDiagnosticsCollectionTermEnded {
				t.Fatalf("between terms a collection started: %v", err)
			}

			// The build that did not stop comes back late: dropped.
			close(src.release)
			waitFor(t, func() bool { return !m.owns(b.ID) })
			time.Sleep(50 * time.Millisecond)
			if again, _ := m.Bundle(b.ID); again.State != "failed" || again.Code != messages.ErrorDiagnosticsCollectionTermEnded {
				t.Fatalf("a late build rewrote the collection: %+v", again)
			}
			if _, err := os.Stat(m.bundleArchive(b.ID)); !os.IsNotExist(err) {
				t.Fatalf("a late build left its archive: %v", err)
			}

			termForCollections(t, m, finalWrite)
			next, err := m.StartBundle(context.Background(), BundleRequest{RequestedBy: "admin"})
			if err != nil {
				t.Fatalf("the next term cannot start a collection: %v", err)
			}
			if done := waitBundle(t, m, next.ID); done.State != "ready" || done.Code != "" {
				t.Fatalf("the next term's collection = %+v", done)
			}
		})
	}
}

// A collection a stopped server left running (its manifest says running and
// no build here owns it) reads as failed with
// DIAGNOSTICS_COLLECTION_INTERRUPTED, in the list and on its own, and the
// next term writes it so; one being built still reads running.
//
//	go test ./internal/server/diagnostics -count=1 -run '^TestACollectionAStoppedServerLeftRunningReadsInterrupted$'
func TestACollectionAStoppedServerLeftRunningReadsInterrupted(t *testing.T) {
	m, _, _ := newManager(t)
	if err := os.MkdirAll(m.BundleDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	// A manifest as a server before the code key wrote it, cut off running.
	const left = `{"id":"20261208-101500-0a1b2c3d","requested_by":"admin","created_at":"2026-12-08T10:15:00Z",` +
		`"from":"2026-12-08T09:15:00Z","to":"2026-12-08T10:15:00Z","deployment_ids":[],"instance_uuids":[],` +
		`"node_uuids":[],"doctor":true,"server_version":"v-old","state":"running","size_bytes":0,"items":[]}`
	path := filepath.Join(m.BundleDir(), "20261208-101500-0a1b2c3d.json")
	if err := os.WriteFile(path, []byte(left), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok := m.Bundle("20261208-101500-0a1b2c3d")
	if !ok || got.State != "failed" || got.Code != messages.ErrorDiagnosticsCollectionInterrupted || got.Error == "" || got.Version != "v-old" {
		t.Fatalf("read = %+v", got)
	}
	if list := m.Bundles(); len(list) != 1 || list[0].Code != messages.ErrorDiagnosticsCollectionInterrupted {
		t.Fatalf("list = %+v", list)
	}

	src := newStuckSnapshot(t, false)
	m.SetSources(src)
	termForCollections(t, m, time.Second)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var onDisk map[string]any
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatal(err)
	}
	if onDisk["state"] != "failed" || onDisk["code"] != "DIAGNOSTICS_COLLECTION_INTERRUPTED" {
		t.Fatalf("the term did not write it as interrupted: %s", raw)
	}

	running, err := m.StartBundle(context.Background(), BundleRequest{RequestedBy: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	<-src.entered
	if now, _ := m.Bundle(running.ID); now.State != "running" || now.Code != "" {
		t.Fatalf("a collection being built reads %+v", now)
	}
	close(src.release)
	waitBundle(t, m, running.ID)
}

// Manifests written before the code key read as they were written: a
// failure keeps its text and no code, a ready collection its size; a new
// manifest writes the key only when there is a code.
//
//	go test ./internal/server/diagnostics -count=1 -run '^TestManifestsWithoutACodeReadAsBefore$'
func TestManifestsWithoutACodeReadAsBefore(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		state string
		err   string
		size  int64
	}{
		{`{"id":"a","requested_by":"admin","created_at":"2026-11-02T10:00:00Z","finished_at":"2026-11-02T10:00:03Z","from":"2026-11-02T09:00:00Z",` +
			`"to":"2026-11-02T10:00:00Z","deployment_ids":[],"instance_uuids":[],"node_uuids":[],"doctor":false,"server_version":"v1",` +
			`"state":"failed","error":"no space left on device","size_bytes":0,"items":[]}`, "failed", "no space left on device", 0},
		{`{"id":"b","requested_by":"admin","created_at":"2026-11-02T10:00:00Z","finished_at":"2026-11-02T10:00:03Z","from":"2026-11-02T09:00:00Z",` +
			`"to":"2026-11-02T10:00:00Z","deployment_ids":[],"instance_uuids":[],"node_uuids":[],"doctor":false,"server_version":"v1",` +
			`"state":"ready","size_bytes":4096,"items":[]}`, "ready", "", 4096},
	} {
		var b Bundle
		if err := json.Unmarshal([]byte(tc.raw), &b); err != nil {
			t.Fatal(err)
		}
		if b.State != tc.state || b.Code != "" || b.Error != tc.err || b.SizeBytes != tc.size {
			t.Fatalf("%s read as %+v", b.ID, b)
		}
		out, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(out), `"code"`) {
			t.Fatalf("a manifest without a code writes the key: %s", out)
		}
	}
	out, err := json.Marshal(Bundle{ID: "c", State: "failed", Code: messages.ErrorDiagnosticsCollectionTermEnded, Error: "e"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"code":"DIAGNOSTICS_COLLECTION_TERM_ENDED"`) {
		t.Fatalf("the code is not written: %s", out)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A term that ends while a collection's outcome is being written waits for
// the write (GWKS-1073): the collection has left the slot by then, and a
// term that returned at once would leave the manifest saying running, which
// the next start records as interrupted although the archive is complete.
// The hook ends the term between the outcome and its write and holds the
// write back; the manifest on disk must say ready once RunTerm returns.
//
//	go test ./internal/server/diagnostics -count=1 -run '^TestATermWaitsForTheOutcomeOfACollectionBeingWritten$'
func TestATermWaitsForTheOutcomeOfACollectionBeingWritten(t *testing.T) {
	m, _, _ := newManager(t)
	ctx, endTerm := context.WithCancel(context.Background())
	defer endTerm()
	held := make(chan string, 1)
	returned := make(chan Bundle, 1)
	go func() {
		m.RunTerm(ctx, 5*time.Second)
		select {
		case id := <-held:
			b, _ := m.readBundle(id)
			returned <- b
		case <-time.After(10 * time.Second):
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !m.inTerm() {
		if time.Now().After(deadline) {
			t.Fatal("the term did not begin")
		}
		time.Sleep(time.Millisecond)
	}
	src := &fakeSources{block: make(chan struct{}), nodeTar: map[string][]byte{"n-run": tarOf(t, map[string]string{"agent.log": ""})}}
	m.SetSources(src)
	var once sync.Once
	m.outcomeHook = func(b Bundle) {
		once.Do(func() {
			held <- b.ID
			endTerm()
			// Long enough for a term that does not wait to return; one
			// that waits returns after this write.
			select {
			case got := <-returned:
				returned <- got
			case <-time.After(300 * time.Millisecond):
			}
		})
	}
	b, err := m.StartBundle(context.Background(), BundleRequest{NodeUUIDs: []string{"n-run"}})
	if err != nil {
		t.Fatal(err)
	}
	close(src.block)
	select {
	case got := <-returned:
		if got.ID != b.ID || got.State != "ready" {
			t.Fatalf("the manifest when the term returned = %+v, want %s ready", got, b.ID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the term did not return")
	}
}
