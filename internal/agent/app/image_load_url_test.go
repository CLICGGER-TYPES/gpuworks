package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/download"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	dockerdrv "gpuworks.ai/gpuworks/internal/agent/runtime/docker"
	"gpuworks.ai/gpuworks/internal/agent/runtime/recording"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/test/ocifixture"
)

const loadURLCanonical = "registry.example/team/runner:v1"

// archiveLoadHarness wires a NodeRuntime to a recording runtime and a faithful
// archive server, and collects every image-node status the agent reports.
type archiveLoadHarness struct {
	node     *NodeRuntime
	driver   *recording.Driver
	server   *httptest.Server
	fixture  *ocifixture.ArchiveServer
	statuses chan proto.ImageNodeStatus
	size     int64
	// archive is what the server serves; loaded is what the runtime was
	// handed, read while the staged file was still there.
	archive []byte
	loaded  chan []byte
}

func newArchiveLoadHarness(t *testing.T, opts ...ocifixture.ArchiveServerOption) *archiveLoadHarness {
	t.Helper()
	archive, err := ocifixture.DockerSaveArchive(ocifixture.DockerSaveOptions{RepoTags: []string{loadURLCanonical}, LayerBytes: 128 << 10})
	if err != nil {
		t.Fatal(err)
	}
	fixture, srv := ocifixture.StartArchiveServer(archive, opts...)
	t.Cleanup(srv.Close)

	driver := recording.New(t.TempDir() + "/spec.json")
	driver.InjectInspection(runtime.ImageInspection{ID: "sha256:loaded", Entrypoint: []string{"/entrypoint.sh"}, Cmd: []string{"--serve"}})
	node := NewNodeRuntime(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})), driver, t.TempDir()+"/models")
	h := &archiveLoadHarness{node: node, driver: driver, server: srv, fixture: fixture, statuses: make(chan proto.ImageNodeStatus, 256), size: int64(len(archive)),
		archive: archive, loaded: make(chan []byte, 4)}
	driver.OnLoadImageFile(func(path string) {
		raw, _ := os.ReadFile(path)
		h.loaded <- raw
	})
	// A retried download does not make the tests wait.
	delay := imageArchiveRetryDelay
	imageArchiveRetryDelay = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(func() { imageArchiveRetryDelay = delay })
	node.link.send = func(kind string, data any) error {
		if kind == proto.TStatusImageNode {
			select {
			case h.statuses <- data.(proto.ImageNodeStatus):
			default:
			}
		}
		return nil
	}
	return h
}

func (h *archiveLoadHarness) url() string { return h.server.URL + "/image.tar" }

func (h *archiveLoadHarness) params(sizeBytes int64) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"canonical_ref":%q,"archive_url":%q,"size_bytes":%d}`, loadURLCanonical, h.url(), sizeBytes))
}

// awaitTerminal collects statuses until present or failed, or fails the test.
func (h *archiveLoadHarness) awaitTerminal(t *testing.T) proto.ImageNodeStatus {
	t.Helper()
	deadline := time.After(20 * time.Second)
	var seen []string
	for {
		select {
		case status := <-h.statuses:
			seen = append(seen, status.State)
			if status.State == "present" || status.State == "failed" {
				return status
			}
		case <-deadline:
			t.Fatalf("no terminal image status; saw %v", seen)
		}
	}
}

// archiveDir is where the agent stages downloads for this node.
func (h *archiveLoadHarness) archiveDir(t *testing.T) string {
	t.Helper()
	dir, err := h.node.imageWork().imageArchiveDir()
	if err != nil {
		t.Fatalf("image archive dir: %v", err)
	}
	return dir
}

// assertNoStagedArchive proves the staged tar and its resume sidecars are gone.
func (h *archiveLoadHarness) assertNoStagedArchive(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(h.archiveDir(t))
	if err != nil {
		t.Fatalf("read archive dir: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("staged archive files left behind: %v", names)
	}
}

func TestRPCImageLoadURLRejectsUnusableRequests(t *testing.T) {
	h := newArchiveLoadHarness(t)
	for _, raw := range []string{
		`{}`,
		`{"canonical_ref":"registry.example/team/runner:v1"}`,
		`{"archive_url":"https://mirror.example/img.tar"}`,
		`{"canonical_ref":"registry.example/team/runner@sha256:abc","archive_url":"https://mirror.example/img.tar"}`,
		`{"canonical_ref":"registry.example/team/runner:v1","archive_url":"ftp://mirror.example/img.tar"}`,
		`{"canonical_ref":"registry.example/team/runner:v1","archive_url":"https://user:pass@mirror.example/img.tar"}`,
		`{"canonical_ref":"registry.example/team/runner:v1","archive_url":"not a url at all"}`,
	} {
		if _, err := h.node.imageWork().rpcImageLoadURL(context.Background(), json.RawMessage(raw)); err == nil {
			t.Errorf("rpcImageLoadURL(%s) unexpectedly succeeded", raw)
		}
	}
	if calls := h.driver.Calls(); len(calls) != 0 {
		t.Fatalf("a rejected request touched the runtime: %v", calls)
	}
	if requests := h.fixture.Requests(); len(requests) != 0 {
		t.Fatalf("a rejected request touched the network: %v", requests)
	}
}

func TestRPCImageLoadURLDownloadsLoadsAndHydrates(t *testing.T) {
	h := newArchiveLoadHarness(t)
	result, err := h.node.imageWork().rpcImageLoadURL(context.Background(), h.params(h.size))
	if err != nil {
		t.Fatal(err)
	}
	// The RPC acknowledges before the transfer runs, exactly like image.pull.
	if got := result.(proto.ImageLoadURLResult); got.State != "syncing" || got.CanonicalRef != loadURLCanonical {
		t.Fatalf("rpc result = %+v", got)
	}
	status := h.awaitTerminal(t)
	if status.State != "present" {
		t.Fatalf("terminal status = %+v", status)
	}
	if status.ImageID != "sha256:loaded" {
		t.Fatalf("the node's image id was not taken from the inspect: %+v", status)
	}
	calls := h.driver.Calls()
	want := []string{
		"LoadImageFile(" + loadURLCanonical + ")",
		"ImageExists(" + loadURLCanonical + ")",
		"InspectImage(" + loadURLCanonical + ")",
	}
	if strings.Join(calls, ",") != strings.Join(want, ",") {
		t.Fatalf("runtime calls = %v, want %v", calls, want)
	}
	// The archive is loaded from the file that was downloaded: no second copy.
	paths := h.driver.LoadedPaths()
	if len(paths) != 1 || !strings.HasPrefix(paths[0], h.archiveDir(t)) || !strings.HasSuffix(paths[0], ".tar") {
		t.Fatalf("loaded paths = %v, want one archive under %s", paths, h.archiveDir(t))
	}
	h.assertNoStagedArchive(t)
}

// While the runtime loads the archive, the node reports the whole archive
// as done, in the archive's own size even when the server's word on it was
// another: the report may take the place of the download's last sample in
// the progress gate, and the server keeps the bytes of the last report that
// names any, so a report without them left a transfer shown downloading at
// the bytes of an earlier sample (GWKS-758).
//
// go test ./internal/agent/app -run TestRPCImageLoadURLReportsTheWholeArchiveWhileLoading
func TestRPCImageLoadURLReportsTheWholeArchiveWhileLoading(t *testing.T) {
	h := newArchiveLoadHarness(t)
	if _, err := h.node.imageWork().rpcImageLoadURL(context.Background(), h.params(h.size/2)); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(20 * time.Second)
	var loading, last *proto.ImageNodeStatus
	for done := false; !done; {
		select {
		case status := <-h.statuses:
			switch status.State {
			case "syncing":
				last = &status
				if status.Message == "loading image archive" {
					loading = &status
				}
			case "present", "failed":
				if status.State != "present" {
					t.Fatalf("terminal status = %+v", status)
				}
				done = true
			}
		case <-deadline:
			t.Fatal("no terminal image status")
		}
	}
	if loading == nil || loading.SizeBytes != h.size || loading.TransferredBytes != h.size {
		t.Fatalf("loading report = %+v, want %d of %d bytes", loading, h.size, h.size)
	}
	if last.TransferredBytes != last.SizeBytes {
		t.Fatalf("the last report before present = %+v", last)
	}
}

func TestRPCImageLoadURLTagsAnArchiveThatCarriedAnotherReference(t *testing.T) {
	h := newArchiveLoadHarness(t)
	const realRef = "gpustack/runner:cuda13.0-vllm0.25.1"
	h.driver.InjectMissingImage(loadURLCanonical)
	h.driver.InjectLoadedRef(realRef)

	if _, err := h.node.imageWork().rpcImageLoadURL(context.Background(), h.params(h.size)); err != nil {
		t.Fatal(err)
	}
	status := h.awaitTerminal(t)
	if status.State != "present" {
		t.Fatalf("terminal status = %+v", status)
	}
	if !strings.Contains(status.Message, realRef) || !strings.Contains(status.Message, loadURLCanonical) {
		t.Fatalf("message = %q, want both references recorded", status.Message)
	}
	calls := h.driver.Calls()
	want := []string{
		"LoadImageFile(" + loadURLCanonical + ")",
		"ImageExists(" + loadURLCanonical + ")",
		"TagImage(" + realRef + "->" + loadURLCanonical + ")",
		"ImageExists(" + loadURLCanonical + ")",
		"InspectImage(" + loadURLCanonical + ")",
	}
	if strings.Join(calls, ",") != strings.Join(want, ",") {
		t.Fatalf("runtime calls = %v, want %v", calls, want)
	}
	h.assertNoStagedArchive(t)
}

func TestRPCImageLoadURLFailsWhenTheArchiveReferenceIsUnknown(t *testing.T) {
	h := newArchiveLoadHarness(t)
	// The archive carried some other reference and the runtime did not print
	// which one, so there is nothing to tag.
	h.driver.InjectMissingImage(loadURLCanonical)
	h.driver.InjectNoLoadedRef()

	if _, err := h.node.imageWork().rpcImageLoadURL(context.Background(), h.params(h.size)); err != nil {
		t.Fatal(err)
	}
	status := h.awaitTerminal(t)
	if status.State != "failed" || !strings.Contains(status.Message, loadURLCanonical) {
		t.Fatalf("terminal status = %+v", status)
	}
	if !strings.Contains(status.Message, "did not report the reference") {
		t.Fatalf("message = %q", status.Message)
	}
	for _, call := range h.driver.Calls() {
		if strings.HasPrefix(call, "TagImage(") {
			t.Fatalf("tagged without knowing the real reference: %v", h.driver.Calls())
		}
	}
	h.assertNoStagedArchive(t)
}

func TestRPCImageLoadURLReportsRuntimeFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		inject     func(*recording.Driver)
		wantState  string
		wantDetail string
	}{
		"load failure": {
			inject:     func(d *recording.Driver) { d.InjectLoadFailure(errors.New("archive is corrupt")) },
			wantState:  "failed",
			wantDetail: "archive is corrupt",
		},
		"tag failure": {
			inject: func(d *recording.Driver) {
				d.InjectMissingImage(loadURLCanonical)
				d.InjectLoadedRef("gpustack/runner:v1")
				d.InjectTagFailure(errors.New("tag denied"))
			},
			wantState:  "failed",
			wantDetail: "tag denied",
		},
		"inspect failure is not fatal": {
			inject:     func(d *recording.Driver) { d.InjectInspectFailure(errors.New("inspect unavailable")) },
			wantState:  "present",
			wantDetail: "",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newArchiveLoadHarness(t)
			tc.inject(h.driver)
			if _, err := h.node.imageWork().rpcImageLoadURL(context.Background(), h.params(h.size)); err != nil {
				t.Fatal(err)
			}
			status := h.awaitTerminal(t)
			if status.State != tc.wantState {
				t.Fatalf("terminal status = %+v, want %s", status, tc.wantState)
			}
			if tc.wantDetail != "" && !strings.Contains(status.Message, tc.wantDetail) {
				t.Fatalf("message = %q, want it to carry %q", status.Message, tc.wantDetail)
			}
			// Whatever happened, the multi-gigabyte staging file is gone.
			h.assertNoStagedArchive(t)
		})
	}
}

func TestRPCImageLoadURLRefusesBeforeTouchingTheNetworkWhenTheDiskIsTooSmall(t *testing.T) {
	h := newArchiveLoadHarness(t)
	// A size no test machine can hold: admission must refuse it outright.
	if _, err := h.node.imageWork().rpcImageLoadURL(context.Background(), h.params(1<<60)); err != nil {
		t.Fatal(err)
	}
	status := h.awaitTerminal(t)
	if status.State != "failed" || !strings.Contains(status.Message, "insufficient disk space") {
		t.Fatalf("terminal status = %+v", status)
	}
	if requests := h.fixture.Requests(); len(requests) != 0 {
		t.Fatalf("admission spent bandwidth before refusing: %v", requests)
	}
	if calls := h.driver.Calls(); len(calls) != 0 {
		t.Fatalf("admission touched the runtime: %v", calls)
	}
}

// stagedFiles lists what the agent left in its archive directory.
func (h *archiveLoadHarness) stagedFiles(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(h.archiveDir(t))
	if err != nil {
		t.Fatalf("read archive dir: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// rangeStarts reads the ranged requests the server recorded from index from
// on: where each started, and how many bytes the transfer asked for. A
// request the client gave up on can reach the server after the next attempt
// began, so the count takes one request per connection's share of the file,
// the one that starts furthest in: a continued download never asks for less
// than an earlier attempt of the same share did.
func (h *archiveLoadHarness) rangeStarts(from int) (starts []int64, asked int64) {
	share := h.size / imageArchiveConnections
	furthest := map[int64][2]int64{}
	for _, line := range h.fixture.Requests()[from:] {
		_, spec, ok := strings.Cut(line, "bytes=")
		if !strings.HasPrefix(line, "GET ") || !ok || spec == "0-0" {
			continue
		}
		var start, end int64
		if _, err := fmt.Sscanf(spec, "%d-%d", &start, &end); err != nil {
			continue
		}
		starts = append(starts, start)
		index := min(start/share, imageArchiveConnections-1)
		if seen, ok := furthest[index]; !ok || start > seen[0] {
			furthest[index] = [2]int64{start, end}
		}
	}
	for _, span := range furthest {
		asked += span[1] - span[0] + 1
	}
	return starts, asked
}

// assertLoadedTheArchive proves the runtime was handed the server's bytes.
func (h *archiveLoadHarness) assertLoadedTheArchive(t *testing.T) {
	t.Helper()
	select {
	case got := <-h.loaded:
		if string(got) != string(h.archive) {
			t.Fatalf("the runtime was handed %d bytes that are not the archive's %d", len(got), len(h.archive))
		}
	default:
		t.Fatal("the runtime was handed no archive")
	}
}

const stagedPartial = "registry.example_team_runner_v1.tar.part"

// A mirror that keeps dropping the transfer fails it, and what was fetched
// stays for the next transfer of the image to continue.
func TestRPCImageLoadURLReportsAMirrorThatDropsTheTransferAndKeepsWhatArrived(t *testing.T) {
	h := newArchiveLoadHarness(t, ocifixture.WithMidStreamBreak(4096))
	if _, err := h.node.imageWork().rpcImageLoadURL(context.Background(), h.params(h.size)); err != nil {
		t.Fatal(err)
	}
	status := h.awaitTerminal(t)
	if status.State != "failed" {
		t.Fatalf("terminal status = %+v", status)
	}
	if !strings.Contains(status.Message, "download") || !strings.Contains(status.Message, h.server.Listener.Addr().String()) {
		t.Fatalf("message = %q, want the failing host named", status.Message)
	}
	// Every attempt of the transfer continued the one before it. The mirror
	// gives a connection 4096 bytes before it drops it, and a drop stops the
	// other connections wherever they are, so each attempt keeps between one
	// and all four connections' 4096 bytes.
	var kept, of int64
	_, tail, _ := strings.Cut(status.Message, "unexpected EOF")
	if _, err := fmt.Sscanf(tail, "; %d of %d bytes are kept, and the next attempt continues from them", &kept, &of); err != nil {
		t.Fatalf("message = %q, want it to say what is kept (%v)", status.Message, err)
	}
	if low, high := int64(4096*imageArchiveAttempts), int64(imageArchiveConnections*4096*imageArchiveAttempts); of != h.size || kept < low || kept > high {
		t.Fatalf("kept %d of %d bytes, want between %d and %d of %d", kept, of, low, high, h.size)
	}
	for _, call := range h.driver.Calls() {
		if strings.HasPrefix(call, "LoadImageFile(") {
			t.Fatal("a truncated download must never reach the runtime")
		}
	}
	// The partial file and its record stay; no finished archive does.
	if got := strings.Join(h.stagedFiles(t), ","); got != stagedPartial+","+stagedPartial+".state" {
		t.Fatalf("staged files after the failure = %s", got)
	}

	// The mirror recovers. The next transfer fetches only what is missing.
	h.fixture.SetMidStreamBreak(0)
	before := len(h.fixture.Requests())
	if _, err := h.node.imageWork().rpcImageLoadURL(context.Background(), h.params(h.size)); err != nil {
		t.Fatal(err)
	}
	if status := h.awaitTerminal(t); status.State != "present" {
		t.Fatalf("terminal status of the continued transfer = %+v", status)
	}
	// It asks for exactly the bytes that were not kept, and what the runtime
	// is handed is the archive byte for byte.
	if starts, asked := h.rangeStarts(before); asked != h.size-kept {
		t.Fatalf("the continued transfer asked for %d bytes (from %v), want the %d that were missing", asked, starts, h.size-kept)
	}
	h.assertLoadedTheArchive(t)
	h.assertNoStagedArchive(t)
}

// A connection that drops during a transfer costs a pause, not the transfer:
// the download continues and the image is loaded.
func TestRPCImageLoadURLContinuesAfterADroppedConnection(t *testing.T) {
	h := newArchiveLoadHarness(t, ocifixture.WithMidStreamBreak(4096))
	// The mirror recovers during the pause before the second attempt.
	pauses, firstAttempt := 0, 0
	imageArchiveRetryDelay = func(int) time.Duration {
		pauses++
		firstAttempt = len(h.fixture.Requests())
		h.fixture.SetMidStreamBreak(0)
		return time.Millisecond
	}
	if _, err := h.node.imageWork().rpcImageLoadURL(context.Background(), h.params(h.size)); err != nil {
		t.Fatal(err)
	}
	if status := h.awaitTerminal(t); status.State != "present" {
		t.Fatalf("terminal status = %+v", status)
	}
	if pauses != 1 {
		t.Fatalf("the transfer paused %d times, want once", pauses)
	}
	// The second attempt did not start over: the connection that was dropped
	// had its 4096 bytes on disk, so less than the whole archive is asked for.
	starts, asked := h.rangeStarts(firstAttempt)
	if low, high := h.size-imageArchiveConnections*4096, h.size-4096; asked < low || asked > high {
		t.Fatalf("the second attempt asked for %d bytes (from %v), want between %d and %d of %d", asked, starts, low, high, h.size)
	}
	h.assertLoadedTheArchive(t)
	h.assertNoStagedArchive(t)
}

// What a failed download left continues only the file it was fetched from:
// an archive replaced on the server is fetched from its first byte.
func TestRPCImageLoadURLStartsOverWhenTheArchiveWasReplaced(t *testing.T) {
	h := newArchiveLoadHarness(t, ocifixture.WithMidStreamBreak(4096))
	if _, err := h.node.imageWork().rpcImageLoadURL(context.Background(), h.params(h.size)); err != nil {
		t.Fatal(err)
	}
	if status := h.awaitTerminal(t); status.State != "failed" {
		t.Fatalf("terminal status = %+v", status)
	}
	// The replacement has the size of the first build and none of its bytes,
	// so a transfer that kept any of what it had would load a mixture.
	replaced := make([]byte, len(h.archive))
	for at, b := range h.archive {
		replaced[at] = ^b
	}
	h.archive = replaced
	h.fixture.SetBody(replaced)
	h.fixture.SetMidStreamBreak(0)
	h.fixture.SetETag(`"another-build"`)
	if _, err := h.node.imageWork().rpcImageLoadURL(context.Background(), h.params(h.size)); err != nil {
		t.Fatal(err)
	}
	if status := h.awaitTerminal(t); status.State != "present" {
		t.Fatalf("terminal status = %+v", status)
	}
	h.assertLoadedTheArchive(t)
	h.assertNoStagedArchive(t)
}

// The server's word that the file is not to be had ends the transfer at
// once and leaves nothing behind; a load that fails leaves nothing either.
func TestRPCImageLoadURLDoesNotRetryOrKeepWhatCannotBeContinued(t *testing.T) {
	h := newArchiveLoadHarness(t)
	missing := json.RawMessage(fmt.Sprintf(`{"canonical_ref":%q,"archive_url":%q}`, loadURLCanonical, h.server.URL+"/gone.tar"))
	if _, err := h.node.imageWork().rpcImageLoadURL(context.Background(), missing); err != nil {
		t.Fatal(err)
	}
	if status := h.awaitTerminal(t); status.State != "failed" || strings.Contains(status.Message, "bytes are kept") {
		t.Fatalf("terminal status = %+v", status)
	}
	var gets int
	for _, line := range h.fixture.Requests() {
		if strings.HasPrefix(line, "GET ") {
			gets++
		}
	}
	if gets != 1 {
		t.Fatalf("a 404 was asked for %d times: %v", gets, h.fixture.Requests())
	}
	h.assertNoStagedArchive(t)

	h.driver.InjectLoadFailure(errors.New("invalid tar header"))
	if _, err := h.node.imageWork().rpcImageLoadURL(context.Background(), h.params(h.size)); err != nil {
		t.Fatal(err)
	}
	if status := h.awaitTerminal(t); status.State != "failed" || !strings.Contains(status.Message, "invalid tar header") {
		t.Fatalf("terminal status of the failed load = %+v", status)
	}
	// An archive the runtime refused is not kept to be refused again.
	h.assertNoStagedArchive(t)
}

// A transfer the operator cancels mid-download is given up: nothing stays.
func TestRPCImageCancelDuringTheDownloadKeepsNothing(t *testing.T) {
	h := newArchiveLoadHarness(t, ocifixture.WithMidStreamBreak(4096))
	cancelParams := json.RawMessage(fmt.Sprintf(`{"canonical_ref":%q,"transfer_id":"t-9"}`, loadURLCanonical))
	// The cancel lands after the first attempt dropped, with bytes on disk.
	imageArchiveRetryDelay = func(int) time.Duration {
		if raw, err := h.node.imageWork().rpcImageCancel(context.Background(), cancelParams); err != nil || !raw.(proto.ImageCancelResult).Cancelled {
			t.Errorf("cancel = %#v, %v", raw, err)
		}
		return time.Minute // the cancel, not the pause, ends the wait
	}
	params := json.RawMessage(fmt.Sprintf(`{"canonical_ref":%q,"archive_url":%q,"size_bytes":%d,"transfer_id":"t-9"}`, loadURLCanonical, h.url(), h.size))
	if _, err := h.node.imageWork().rpcImageLoadURL(context.Background(), params); err != nil {
		t.Fatal(err)
	}
	if status := h.awaitTerminal(t); status.State != "failed" || !strings.Contains(status.Message, "cancelled") || strings.Contains(status.Message, "bytes are kept") {
		t.Fatalf("terminal status = %+v", status)
	}
	h.assertNoStagedArchive(t)
}

// Partial files nobody continued are removed when another transfer starts;
// recent ones, and the files of the transfer itself, are left alone.
func TestStaleImageArchivesAreSwept(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	old := now.Add(-imageArchivePartialMaxAge - time.Hour)
	recent := now.Add(-time.Hour)
	for name, at := range map[string]time.Time{
		"old.tar.part": old, "old.tar.part.state": old, "old-finished.tar": old,
		"recent.tar.part": recent, "recent.tar.part.state": recent,
		"mine.tar.part": old, "mine.tar.part.state": old,
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	sweepStaleImageArchives(dir, filepath.Join(dir, "mine.tar"), now)
	entries, _ := os.ReadDir(dir)
	var left []string
	for _, entry := range entries {
		left = append(left, entry.Name())
	}
	if want := "mine.tar.part,mine.tar.part.state,recent.tar.part,recent.tar.part.state,subdir"; strings.Join(left, ",") != want {
		t.Fatalf("left after the sweep = %v, want %s", left, want)
	}
	// A directory that is not there is nothing to sweep.
	sweepStaleImageArchives(filepath.Join(dir, "missing"), "x", now)
}

func TestImageDownloadIsRetriedOnlyWhenItCanHelp(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"a dropped connection": {io.ErrUnexpectedEOF, true},
		"a server error":       {&download.StatusError{Code: 503}, true},
		"too many requests":    {&download.StatusError{Code: 429}, true},
		"a request timeout":    {&download.StatusError{Code: 408}, true},
		"not found":            {&download.StatusError{Code: 404}, false},
		"forbidden":            {&download.StatusError{Code: 403}, false},
		"a wrapped 404":        {fmt.Errorf("probe: %w", &download.StatusError{Code: 404}), false},
	} {
		if got := imageDownloadRetryable(ctx, c.err); got != c.want {
			t.Errorf("%s: retryable = %v, want %v", name, got, c.want)
		}
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if imageDownloadRetryable(stopped, io.ErrUnexpectedEOF) {
		t.Error("a stopped transfer is retried")
	}
}

func TestRPCImageLoadURLFallsBackToOneConnectionWithoutRangeSupport(t *testing.T) {
	h := newArchiveLoadHarness(t, ocifixture.WithoutRangeSupport())
	// A server that ignores Range also cannot report a trustworthy size ahead
	// of time, so the request carries none: admission is skipped and the
	// download still has to work.
	if _, err := h.node.imageWork().rpcImageLoadURL(context.Background(), h.params(0)); err != nil {
		t.Fatal(err)
	}
	if status := h.awaitTerminal(t); status.State != "present" {
		t.Fatalf("terminal status = %+v", status)
	}
	h.assertNoStagedArchive(t)
}

func TestRPCImageLoadURLSerializesWithOtherImageWorkAndSaysSo(t *testing.T) {
	h := newArchiveLoadHarness(t)
	// The image slot is what keeps two large image operations off one disk at the
	// same time. Hold it and prove the load waits — and that waiting is
	// reported, because a queued transfer that says nothing is indistinguish-
	// able from a stalled one on the progress column.
	h.node.imageWork().slot.Lock()
	if _, err := h.node.imageWork().rpcImageLoadURL(context.Background(), h.params(h.size)); err != nil {
		h.node.imageWork().slot.Unlock()
		t.Fatal(err)
	}
	select {
	case status := <-h.statuses:
		if !strings.Contains(status.Message, "waiting for another image operation") {
			h.node.imageWork().slot.Unlock()
			t.Fatalf("a queued load reported %+v, want the waiting notice", status)
		}
	case <-time.After(3 * time.Second):
		h.node.imageWork().slot.Unlock()
		t.Fatal("a queued load must say it is waiting")
	}
	if requests := h.fixture.Requests(); len(requests) != 0 {
		h.node.imageWork().slot.Unlock()
		t.Fatalf("load downloaded while the image lock was held: %v", requests)
	}
	h.node.imageWork().slot.Unlock()
	if status := h.awaitTerminal(t); status.State != "present" {
		t.Fatalf("terminal status = %+v", status)
	}
}

// A cancel names one attempt. The same image can have a transfer wedged in its
// runtime and a retry queued behind it, so the transfer id — not the reference —
// is what makes the stop land on the intended one.
func TestRPCImageCancelStopsTheNamedQueuedTransfer(t *testing.T) {
	h := newArchiveLoadHarness(t)
	params := json.RawMessage(fmt.Sprintf(`{"canonical_ref":%q,"archive_url":%q,"size_bytes":%d,"transfer_id":"t-1"}`,
		loadURLCanonical, h.url(), h.size))
	// Hold the image slot so the transfer is still queued when the cancel lands.
	h.node.imageWork().slot.Lock()
	if _, err := h.node.imageWork().rpcImageLoadURL(context.Background(), params); err != nil {
		h.node.imageWork().slot.Unlock()
		t.Fatal(err)
	}
	select {
	case status := <-h.statuses:
		if !strings.Contains(status.Message, "waiting for another image operation") {
			h.node.imageWork().slot.Unlock()
			t.Fatalf("queued transfer reported %+v", status)
		}
	case <-time.After(3 * time.Second):
		h.node.imageWork().slot.Unlock()
		t.Fatal("the queued transfer never said it was waiting")
	}

	cancelParams := json.RawMessage(fmt.Sprintf(`{"canonical_ref":%q,"transfer_id":"t-1"}`, loadURLCanonical))
	raw, err := h.node.imageWork().rpcImageCancel(context.Background(), cancelParams)
	if err != nil {
		h.node.imageWork().slot.Unlock()
		t.Fatal(err)
	}
	if result, ok := raw.(proto.ImageCancelResult); !ok || !result.Cancelled {
		h.node.imageWork().slot.Unlock()
		t.Fatalf("cancel result = %#v", raw)
	}
	// Cancelling the same attempt twice, or one that never existed, is a no-op
	// rather than an error: the server may race the cancel against the terminal
	// status.
	unknown := json.RawMessage(fmt.Sprintf(`{"canonical_ref":%q,"transfer_id":"t-2"}`, loadURLCanonical))
	if raw, err = h.node.imageWork().rpcImageCancel(context.Background(), unknown); err != nil {
		h.node.imageWork().slot.Unlock()
		t.Fatal(err)
	}
	if result, ok := raw.(proto.ImageCancelResult); !ok || result.Cancelled {
		h.node.imageWork().slot.Unlock()
		t.Fatalf("unknown transfer cancel = %#v", raw)
	}

	h.node.imageWork().slot.Unlock()
	if status := h.awaitTerminal(t); status.State != "failed" || !strings.Contains(status.Message, "cancelled") {
		t.Fatalf("terminal status after cancel = %+v", status)
	}
	h.assertNoStagedArchive(t)
}

func TestRPCImageLoadURLReportsProgressAgainstTheArchiveSize(t *testing.T) {
	h := newArchiveLoadHarness(t)
	if _, err := h.node.imageWork().rpcImageLoadURL(context.Background(), h.params(h.size)); err != nil {
		t.Fatal(err)
	}
	var syncing []proto.ImageNodeStatus
	deadline := time.After(20 * time.Second)
	for {
		var status proto.ImageNodeStatus
		select {
		case status = <-h.statuses:
		case <-deadline:
			t.Fatal("no terminal image status")
		}
		if status.State == "present" {
			if status.SizeBytes != h.size {
				t.Fatalf("final size = %d, want the archive size %d", status.SizeBytes, h.size)
			}
			break
		}
		if status.State == "failed" {
			t.Fatalf("unexpected failure: %+v", status)
		}
		syncing = append(syncing, status)
	}
	if len(syncing) == 0 {
		t.Fatal("no syncing status was reported")
	}
	for _, status := range syncing {
		if status.State != "syncing" {
			t.Fatalf("intermediate status = %+v, want syncing", status)
		}
		if status.TransferredBytes > status.SizeBytes && status.SizeBytes > 0 {
			t.Fatalf("progress exceeded the total: %+v", status)
		}
	}
}

func TestRPCImageLoadURLFailsWhenTheRuntimeCannotLoadAFile(t *testing.T) {
	// A runtime without ImageFileLoader must be refused with a clear message
	// rather than silently falling back to a reader-based load.
	node := NewNodeRuntime(slog.Default(), &imagePullTestDriver{tagImage: true}, t.TempDir()+"/models")
	statuses := make(chan proto.ImageNodeStatus, 8)
	node.link.send = func(kind string, data any) error {
		if kind == proto.TStatusImageNode {
			statuses <- data.(proto.ImageNodeStatus)
		}
		return nil
	}
	raw := json.RawMessage(fmt.Sprintf(`{"canonical_ref":%q,"archive_url":"https://mirror.example/img.tar"}`, loadURLCanonical))
	if _, err := node.imageWork().rpcImageLoadURL(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	select {
	case status := <-statuses:
		if status.State != "failed" || !strings.Contains(status.Message, "cannot load an image archive from a file") {
			t.Fatalf("status = %+v", status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no status reported")
	}
}

func TestCheckImageArchiveSpaceRequiresRoomForTheExpansion(t *testing.T) {
	dir := t.TempDir()
	// An unknown size is not a reason to refuse: nothing can be checked.
	if err := checkImageArchiveSpace(dir, 0, 0); err != nil {
		t.Fatalf("unknown size = %v, want no refusal", err)
	}
	if err := checkImageArchiveSpace(dir, -1, 0); err != nil {
		t.Fatalf("negative size = %v, want no refusal", err)
	}
	// A small archive fits on any machine that can run the test suite.
	if err := checkImageArchiveSpace(dir, 1<<20, 0); err != nil {
		t.Fatalf("1 MiB archive refused: %v", err)
	}
	err := checkImageArchiveSpace(dir, 1<<60, 0)
	if err == nil || !strings.Contains(err.Error(), "insufficient disk space") {
		t.Fatalf("1 EiB archive = %v, want a refusal", err)
	}
	// What a partial file of the archive already holds is not asked for
	// again: the refusal names a requirement smaller by exactly that much.
	held := int64(1) << 59
	resumed := checkImageArchiveSpace(dir, 1<<60, held)
	var full, less int64
	if _, scanErr := fmt.Sscanf(err.Error()[strings.Index(err.Error(), "required="):], "required=%d", &full); scanErr != nil {
		t.Fatal(scanErr)
	}
	if resumed == nil {
		t.Fatal("half of 1 EiB held = no refusal")
	}
	if _, scanErr := fmt.Sscanf(resumed.Error()[strings.Index(resumed.Error(), "required="):], "required=%d", &less); scanErr != nil || full-less != held {
		t.Fatalf("requirement with %d bytes held = %d, without = %d (%v)", held, less, full, scanErr)
	}
	// A count that cannot be this archive's is not believed.
	// The free space in the message changes between two calls on a busy
	// machine, so the requirement is what is compared.
	bogus, ignored := checkImageArchiveSpace(dir, 1<<60, 1<<61), int64(0)
	if bogus == nil {
		t.Fatal("more held than the archive is large = no refusal")
	}
	if _, scanErr := fmt.Sscanf(bogus.Error()[strings.Index(bogus.Error(), "required="):], "required=%d", &ignored); scanErr != nil || ignored != full {
		t.Fatalf("more held than the archive is large asks for %d, want %d (%v)", ignored, full, scanErr)
	}
	// The message has to explain the 2.2x headroom, not just the archive size.
	if !strings.Contains(err.Error(), "expansion_and_margin") {
		t.Fatalf("refusal message = %v", err)
	}
}

func TestImageArchiveClientBoundsRedirectsAndRechecksTheTarget(t *testing.T) {
	var loop *httptest.Server
	loop = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, loop.URL+r.URL.Path, http.StatusFound)
	}))
	defer loop.Close()
	client := imageArchiveClient(nil)
	if _, err := client.Get(loop.URL + "/image.tar"); err == nil || !strings.Contains(err.Error(), "stopped after 5 redirects") {
		t.Fatalf("redirect loop = %v, want the 5-hop bound", err)
	}

	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "ftp://elsewhere.example/img.tar", http.StatusFound)
	}))
	defer elsewhere.Close()
	if _, err := client.Get(elsewhere.URL + "/image.tar"); err == nil || !strings.Contains(err.Error(), "not http or https") {
		t.Fatalf("scheme redirect = %v, want the scheme rule re-applied", err)
	}
}

func TestRuntimeImageStoreRootFollowsTheRuntime(t *testing.T) {
	for driver, want := range map[string]string{
		"docker":    "/var/lib/docker",
		"nerdctl":   "/var/lib/containerd",
		"udocker":   "/srv/agent/udocker",
		"recording": "",
	} {
		if got := runtimeImageStoreRoot(driver, "/srv/agent/models"); got != want {
			t.Errorf("runtimeImageStoreRoot(%q) = %q, want %q", driver, got, want)
		}
	}
}

// A stand-in named after a real runtime does not own that runtime's image
// store, so its archives are never staged in the host's /var/lib/docker; a
// real driver of that name does own it.
func TestAStandInDriverOwnsNoImageStore(t *testing.T) {
	h := newArchiveLoadHarness(t)
	if h.driver.Name() != runtime.DriverDocker {
		t.Fatalf("the recording driver is named %q, want it to stand in for docker", h.driver.Name())
	}
	if got := h.node.imageWork().imageStoreRoot(); got != "" {
		t.Fatalf("a stand-in for docker claims the image store %s", got)
	}
	real := NewNodeRuntime(slog.Default(), dockerdrv.New(), t.TempDir()+"/models")
	if got := real.imageWork().imageStoreRoot(); got != "/var/lib/docker" {
		t.Fatalf("docker's image store = %q, want /var/lib/docker", got)
	}
	// Nor does the stand-in report the host's Docker data root as its
	// runtime disk, which the scheduler would hold image sizes against.
	reportsDockerDisk := func(n *NodeRuntime) bool {
		for _, usage := range nodePathUsage(n.ModelsRoot(), n.stateDir, n.runtimeDriver(), n.engine, n.storageWork()) {
			if usage.Kind == runtime.DriverDocker {
				return true
			}
		}
		return false
	}
	if goruntime.GOOS == "darwin" {
		return
	}
	if reportsDockerDisk(h.node) {
		t.Fatal("a stand-in for docker reports the host's Docker data root")
	}
	if !reportsDockerDisk(real) {
		t.Fatal("a docker node does not report its data root")
	}
}

// The agent sweeps by itself: once when it starts and at every tick, without
// a transfer to trigger it, and never a file a download wrote to recently.
func TestStaleImageArchivesAreSweptWithoutATransfer(t *testing.T) {
	h := newArchiveLoadHarness(t)
	images := h.node.imageWork()
	dir, err := images.imageArchiveDir()
	if err != nil {
		t.Fatal(err)
	}
	if dirs := images.imageArchiveDirs(); len(dirs) == 0 || dirs[0] != dir {
		t.Fatalf("archive directories = %v, the one transfers use is %s", dirs, dir)
	}
	write := func(name string, age time.Duration) {
		t.Helper()
		path, at := filepath.Join(dir, name), time.Now().Add(-age)
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	left := func() string {
		entries, _ := os.ReadDir(dir)
		var names []string
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		return strings.Join(names, ",")
	}
	write("old.tar.part", imageArchivePartialMaxAge+time.Hour)
	write("recent.tar.part", time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	tick, swept := make(chan time.Time), make(chan struct{})
	go func() { images.sweepArchives(ctx, tick); close(swept) }()
	// The first sweep needs no tick; a tick is taken only after it.
	write("later.tar.part", imageArchivePartialMaxAge+time.Hour)
	tick <- time.Now()
	tick <- time.Now()
	if got := left(); got != "recent.tar.part" {
		t.Fatalf("left after two sweeps = %s", got)
	}
	cancel()
	<-swept
}

// A transfer that continues an old partial file marks it as in use, so the
// periodic sweep leaves it alone.
func TestContinuingATransferKeepsItsPartialFromTheSweep(t *testing.T) {
	dir := t.TempDir()
	archive, old := filepath.Join(dir, "mine.tar"), time.Now().Add(-imageArchivePartialMaxAge-time.Hour)
	for _, name := range []string{"mine.tar.part", "mine.tar.part.state", "other.tar.part"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	touchArchive(archive, time.Now())
	sweepStaleImageArchives(dir, "", time.Now())
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if got := strings.Join(names, ","); got != "mine.tar.part,mine.tar.part.state" {
		t.Fatalf("left = %s", got)
	}
}
