package app

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

type detailFixture struct {
	store *store.Store
	node  string
	run   *store.BenchmarkRun
}

func newDetailFixture(t *testing.T, capMB int) detailFixture {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, "benchmark_detail_sink"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	node, _, err := st.CreateNodePending("load-node", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{Name: "detail", State: "running", LoadOrigin: node.UUID, KeepDetail: true, DetailCapMB: capMB}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InTenant(store.DefaultTenantID).UpsertBenchmarkPoint(&store.BenchmarkPoint{RunID: run.ID, Seq: 1, State: "done"}); err != nil {
		t.Fatal(err)
	}
	return detailFixture{store: st, node: node.UUID, run: run}
}

func (f detailFixture) sink(t *testing.T, root string) *agentBenchmarkDetailSink {
	t.Helper()
	return newAgentBenchmarkDetailSink(root, f.store, nil, slog.New(slog.DiscardHandler))
}

// agentChunks is a point's detail the way the agent sends it: one gzip JSONL
// stream of version 1 records cut into proto.BenchmarkDetailChunkSize chunks,
// the last one shorter and final. Random error text keeps it from
// compressing into a single chunk.
func (f detailFixture) agentChunks(t *testing.T, records int) []proto.BenchmarkStatus {
	t.Helper()
	random := rand.New(rand.NewSource(int64(records)))
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	for i := range records {
		noise := make([]byte, 600)
		random.Read(noise)
		line, _ := json.Marshal(map[string]any{"version": 1, "run_id": f.run.ID, "point_seq": 1, "session_id": fmt.Sprintf("session-%d", i), "turn": 1, "planned_turns": 1, "attempt": 1, "error_text": hex.EncodeToString(noise)})
		_, _ = zw.Write(append(line, '\n'))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	var out []proto.BenchmarkStatus
	body := buf.Bytes()
	for seq := 0; ; seq++ {
		n := min(len(body), proto.BenchmarkDetailChunkSize)
		status := proto.BenchmarkStatus{ID: f.run.ID, State: "running", PointIndex: 1, DetailSeq: seq, DetailChunk: append([]byte(nil), body[:n]...)}
		body = body[n:]
		if len(body) == 0 && n < proto.BenchmarkDetailChunkSize {
			status.DetailFinal = true
			return append(out, status)
		}
		out = append(out, status)
	}
}

func (f detailFixture) send(sink *agentBenchmarkDetailSink, chunks ...proto.BenchmarkStatus) {
	for _, chunk := range chunks {
		sink.Handle(f.node, chunk)
	}
}

func (f detailFixture) point(t *testing.T) *store.BenchmarkPoint {
	t.Helper()
	point, err := f.store.GetBenchmarkPoint(f.run.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	return point
}

func (f detailFixture) warned(t *testing.T) bool {
	t.Helper()
	run, err := f.store.GetBenchmarkRun(f.run.ID)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Contains(run.Warnings, proto.BenchmarkWarningDetailPartsMissing)
}

// readDetail returns the records of a published file and whether it ends in
// the truncation marker; the file must be one whole gzip stream.
func readDetail(t *testing.T, path string) (records int, truncated bool) {
	t.Helper()
	if !benchexec.DetailValid(path, 64<<20) {
		t.Fatalf("%s is not a whole gzip stream", path)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	scan := bufio.NewScanner(gz)
	scan.Buffer(make([]byte, 4096), 1<<20)
	for scan.Scan() {
		if scan.Text() == `{"truncated":true}` {
			truncated = true
			continue
		}
		if truncated {
			t.Fatal("a record follows the truncation marker")
		}
		records++
	}
	return records, truncated
}

func dotFiles(t *testing.T, root string) []string {
	t.Helper()
	entries, _ := os.ReadDir(root)
	var out []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			out = append(out, entry.Name())
		}
	}
	return out
}

func TestDetailSinkPublishesAWholeStreamUnderItsDigest(t *testing.T) {
	f := newDetailFixture(t, 20)
	root := t.TempDir()
	chunks := f.agentChunks(t, 400)
	if len(chunks) < 3 {
		t.Fatalf("fixture produced %d chunks; want several", len(chunks))
	}
	sink := f.sink(t, root)
	// A chunk delivered twice (a replayed send that had arrived) is skipped.
	f.send(sink, chunks[0], chunks[1], chunks[1])
	f.send(sink, chunks[2:]...)
	point := f.point(t)
	// The point references the published name alone (ADR 0118 decision 12).
	if filepath.Base(point.DetailPath) != point.DetailPath || !strings.HasPrefix(point.DetailPath, fmt.Sprintf("run-%d-point-1-", f.run.ID)) {
		t.Fatalf("detail path %q", point.DetailPath)
	}
	if records, truncated := readDetail(t, filepath.Join(root, point.DetailPath)); records != 400 || truncated {
		t.Fatalf("records=%d truncated=%v", records, truncated)
	}
	if f.warned(t) || len(dotFiles(t, root)) != 0 {
		t.Fatalf("warned=%v staging=%v", f.warned(t), dotFiles(t, root))
	}
	// A late duplicate of the final chunk changes nothing.
	f.send(sink, chunks[len(chunks)-1])
	if again := f.point(t); again.DetailPath != point.DetailPath || f.warned(t) {
		t.Fatalf("a late final chunk changed the point: %q warned=%v", again.DetailPath, f.warned(t))
	}
	// Another node's chunks for the run are not this node's to write.
	other := f
	other.node = "another-node"
	other.send(sink, chunks[0])
	if staged := dotFiles(t, root); len(staged) != 0 {
		t.Fatalf("another node staged %v", staged)
	}
}

// The case of GWKS-691: chunks 0..j-1 reach member A, the rest member B. B
// never saw chunk 0, so it publishes nothing and records the warning; A
// publishes its prefix once its session ended because it stopped leading.
// Whichever comes first, the point ends with A's prefix, valid and marked
// truncated, and no name holds different bytes on the two members.
func TestDetailSinkSplitAcrossMembersKeepsTheOldMembersPrefix(t *testing.T) {
	for _, order := range []string{"b-final-first", "a-leaves-first"} {
		t.Run(order, func(t *testing.T) {
			f := newDetailFixture(t, 20)
			rootA, rootB := t.TempDir(), t.TempDir()
			memberA, memberB := f.sink(t, rootA), f.sink(t, rootB)
			chunks := f.agentChunks(t, 400)
			j := len(chunks) / 2
			f.send(memberA, chunks[:j]...)
			if order == "b-final-first" {
				f.send(memberB, chunks[j:]...)
				if point := f.point(t); point.DetailPath != "" || !f.warned(t) {
					t.Fatalf("B registered %q warned=%v", point.DetailPath, f.warned(t))
				}
				memberA.NodeLeft(f.node)
			} else {
				memberA.NodeLeft(f.node)
				f.send(memberB, chunks[j:]...)
			}
			point := f.point(t)
			if _, err := os.Stat(filepath.Join(rootA, point.DetailPath)); err != nil {
				t.Fatalf("detail path %q, want A's prefix: %v", point.DetailPath, err)
			}
			records, truncated := readDetail(t, filepath.Join(rootA, point.DetailPath))
			if records == 0 || records >= 400 || !truncated || !f.warned(t) {
				t.Fatalf("records=%d truncated=%v warned=%v", records, truncated, f.warned(t))
			}
			namesA, _ := os.ReadDir(rootA)
			namesB, _ := os.ReadDir(rootB)
			if len(namesA) != 1 || len(namesB) != 0 {
				t.Fatalf("A holds %v, B holds %v; want only A's published prefix", namesA, namesB)
			}
		})
	}
}

func TestDetailSinkGapPublishesTheUsablePrefix(t *testing.T) {
	for name, drop := range map[string]func([]proto.BenchmarkStatus) []proto.BenchmarkStatus{
		"missing chunk": func(c []proto.BenchmarkStatus) []proto.BenchmarkStatus {
			return append(append([]proto.BenchmarkStatus(nil), c[:2]...), c[3:]...)
		},
		"short chunk": func(c []proto.BenchmarkStatus) []proto.BenchmarkStatus {
			out := append([]proto.BenchmarkStatus(nil), c...)
			out[2].DetailChunk = out[2].DetailChunk[:100]
			return out
		},
		"reordered": func(c []proto.BenchmarkStatus) []proto.BenchmarkStatus {
			out := append([]proto.BenchmarkStatus(nil), c...)
			out[2], out[3] = out[3], out[2]
			return out
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDetailFixture(t, 20)
			root := t.TempDir()
			chunks := f.agentChunks(t, 600)
			f.send(f.sink(t, root), drop(chunks)...)
			point := f.point(t)
			records, truncated := readDetail(t, filepath.Join(root, point.DetailPath))
			if records == 0 || records >= 600 || !truncated || !f.warned(t) {
				t.Fatalf("records=%d truncated=%v warned=%v", records, truncated, f.warned(t))
			}
			if staged := dotFiles(t, root); len(staged) != 0 {
				t.Fatalf("staging left: %v", staged)
			}
		})
	}
	t.Run("no usable prefix", func(t *testing.T) {
		f := newDetailFixture(t, 20)
		root := t.TempDir()
		chunks := f.agentChunks(t, 400)
		f.send(f.sink(t, root), chunks[1:]...)
		if point := f.point(t); point.DetailPath != "" || !f.warned(t) || len(dotFiles(t, root)) != 0 {
			t.Fatalf("path=%q warned=%v staging=%v", point.DetailPath, f.warned(t), dotFiles(t, root))
		}
	})
}

// A stream over the run's cap is cut where it no longer fits: that is a
// truncation the cap explains, not missing parts.
func TestDetailSinkCapTruncatesWithoutThePartsMissingWarning(t *testing.T) {
	f := newDetailFixture(t, 1)
	root := t.TempDir()
	chunks := f.agentChunks(t, 2500)
	if total := len(chunks) * proto.BenchmarkDetailChunkSize; total < 1<<20 {
		t.Fatalf("fixture is %d bytes, under the 1 MiB cap", total)
	}
	f.send(f.sink(t, root), chunks...)
	records, truncated := readDetail(t, filepath.Join(root, f.point(t).DetailPath))
	if records == 0 || records >= 2500 || !truncated || f.warned(t) {
		t.Fatalf("records=%d truncated=%v warned=%v", records, truncated, f.warned(t))
	}
}

// Contiguity is read from the staging file: a new sink (a restart, a new
// business generation) continues a run still in progress where the earlier
// one stopped.
func TestDetailSinkContinuesAcrossANewSink(t *testing.T) {
	f := newDetailFixture(t, 20)
	root := t.TempDir()
	chunks := f.agentChunks(t, 400)
	f.send(f.sink(t, root), chunks[:2]...)
	f.send(f.sink(t, root), chunks[2:]...)
	if records, truncated := readDetail(t, filepath.Join(root, f.point(t).DetailPath)); records != 400 || truncated || f.warned(t) {
		t.Fatalf("records=%d truncated=%v warned=%v", records, truncated, f.warned(t))
	}
}

// A new sink settles staging it can no longer receive (ADR 0118 decision 6)
// and leaves the rest.
func TestDetailSinkSettlesStagingWhenItIsAssembled(t *testing.T) {
	f := newDetailFixture(t, 20)
	root := t.TempDir()
	chunks := f.agentChunks(t, 400)
	f.send(f.sink(t, root), chunks[:2]...) // run 1 point 1: the run then ends
	if err := f.store.ApplyBenchmarkStatus(mustNodeID(t, f), proto.BenchmarkStatus{ID: f.run.ID, State: "done"}); err != nil {
		t.Fatal(err)
	}
	live, err := f.store.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{State: "running", LoadOrigin: f.node, KeepDetail: true}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	server, err := f.store.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{State: "done", LoadOrigin: "server", KeepDetail: true}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	published, err := f.store.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{State: "done", LoadOrigin: f.node, KeepDetail: true}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.InTenant(store.DefaultTenantID).UpsertBenchmarkPoint(&store.BenchmarkPoint{RunID: published.ID, Seq: 1, State: "done", DetailPath: filepath.Join(root, "published.jsonl.gz")}); err != nil {
		t.Fatal(err)
	}
	keep := map[string]bool{
		filepath.Base(benchexec.DetailStagingPath(root, live.ID, 1)):   true,
		filepath.Base(benchexec.DetailStagingPath(root, server.ID, 1)): true,
	}
	for _, path := range []string{
		benchexec.DetailStagingPath(root, live.ID, 1),
		benchexec.DetailStagingPath(root, server.ID, 1),
		benchexec.DetailStagingPath(root, published.ID, 1),
		benchexec.DetailStagingPath(root, 9999, 1),
		benchexec.DetailStagingPath(root, f.run.ID, 1) + ".salvage-123",
	} {
		if err := os.WriteFile(path, []byte("staged"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.sink(t, root)
	for _, name := range dotFiles(t, root) {
		if !keep[name] {
			t.Fatalf("%s survived settling; left %v", name, dotFiles(t, root))
		}
	}
	if len(dotFiles(t, root)) != len(keep) {
		t.Fatalf("left %v, want %v", dotFiles(t, root), keep)
	}
	records, truncated := readDetail(t, filepath.Join(root, f.point(t).DetailPath))
	if records == 0 || !truncated || !f.warned(t) {
		t.Fatalf("finished run: records=%d truncated=%v warned=%v", records, truncated, f.warned(t))
	}
	// NodeLeft settles only the node's own runs.
	f.sink(t, root).NodeLeft("another-node")
	if len(dotFiles(t, root)) != len(keep) {
		t.Fatalf("another node's departure settled %v", dotFiles(t, root))
	}
	f.sink(t, root).NodeLeft(f.node)
	if left := dotFiles(t, root); len(left) != 1 || left[0] != filepath.Base(benchexec.DetailStagingPath(root, server.ID, 1)) {
		t.Fatalf("after the node left: %v", left)
	}
}

func mustNodeID(t *testing.T, f detailFixture) uint {
	t.Helper()
	node, err := f.store.NodeByUUID(f.node)
	if err != nil {
		t.Fatal(err)
	}
	return node.ID
}

// A settlement that cannot publish keeps the staging file, and the next one
// publishes it: no prefix is lost to a failed write.
func TestDetailSinkKeepsStagingWhenPublishingFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the directory permission this test relies on")
	}
	f := newDetailFixture(t, 20)
	root := t.TempDir()
	chunks := f.agentChunks(t, 400)
	sink := f.sink(t, root)
	f.send(sink, chunks[:2]...)
	if err := os.Chmod(root, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
	sink.NodeLeft(f.node)
	if point := f.point(t); point.DetailPath != "" {
		t.Fatalf("published %q into a read-only directory", point.DetailPath)
	}
	if staged := dotFiles(t, root); len(staged) != 1 {
		t.Fatalf("staging after a failed settlement: %v", staged)
	}
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	sink.NodeLeft(f.node)
	records, truncated := readDetail(t, filepath.Join(root, f.point(t).DetailPath))
	if records == 0 || !truncated || !f.warned(t) || len(dotFiles(t, root)) != 0 {
		t.Fatalf("records=%d truncated=%v warned=%v left=%v", records, truncated, f.warned(t), dotFiles(t, root))
	}
}

// Every chunk arrived in order but the stream fails verification (a broken
// checksum): it is not published as whole; its prefix is, with the warning.
func TestDetailSinkVerifiesAContiguousStreamBeforePublishing(t *testing.T) {
	f := newDetailFixture(t, 20)
	root := t.TempDir()
	chunks := f.agentChunks(t, 400)
	last := &chunks[len(chunks)-1]
	if len(last.DetailChunk) < 8 {
		t.Fatalf("final chunk of %d bytes holds no whole trailer", len(last.DetailChunk))
	}
	last.DetailChunk[len(last.DetailChunk)-8] ^= 0xff // the CRC32 of the trailer
	f.send(f.sink(t, root), chunks...)
	records, truncated := readDetail(t, filepath.Join(root, f.point(t).DetailPath))
	if records == 0 || !truncated || !f.warned(t) || len(dotFiles(t, root)) != 0 {
		t.Fatalf("records=%d truncated=%v warned=%v left=%v", records, truncated, f.warned(t), dotFiles(t, root))
	}
}

// failingCommits is the store whose first commits of a point's detail
// reference fail, as a write does while dqlite has no leader.
type failingCommits struct {
	*store.Store
	failures int
}

func (f *failingCommits) SetBenchmarkPointDetail(tenant store.TenantID, runID uint, seq int, path string) error {
	if f.failures > 0 {
		f.failures--
		return errors.New("database is locked")
	}
	return f.Store.SetBenchmarkPointDetail(tenant, runID, seq, path)
}

func (f detailFixture) end(t *testing.T, sink *agentBenchmarkDetailSink) {
	t.Helper()
	if err := f.store.ApplyBenchmarkStatus(mustNodeID(t, f), proto.BenchmarkStatus{ID: f.run.ID, State: "done"}); err != nil {
		t.Fatal(err)
	}
	sink.RunEnded(f.node, f.run.ID)
}

// A whole stream whose reference failed to commit is published when the run
// ends, not at the next assembly: until then the point would read as
// incomplete while its whole detail sits here.
func TestDetailSinkPublishesAWholeStreamWhenTheRunEndsAfterAFailedCommit(t *testing.T) {
	f := newDetailFixture(t, 20)
	root := t.TempDir()
	sink := newAgentBenchmarkDetailSink(root, &failingCommits{Store: f.store, failures: 1}, nil, slog.New(slog.DiscardHandler))
	f.send(sink, f.agentChunks(t, 400)...)
	if point := f.point(t); point.DetailPath != "" || len(dotFiles(t, root)) != 1 {
		t.Fatalf("after the failed commit: path=%q staging=%v", point.DetailPath, dotFiles(t, root))
	}
	f.end(t, sink)
	records, truncated := readDetail(t, filepath.Join(root, f.point(t).DetailPath))
	if records != 400 || truncated || f.warned(t) || len(dotFiles(t, root)) != 0 {
		t.Fatalf("records=%d truncated=%v warned=%v left=%v", records, truncated, f.warned(t), dotFiles(t, root))
	}
}

// A crash after the publication's link and before its commit leaves the
// staging file linked to the published name. The restarted member keeps it
// while the run is in progress and publishes it, under the same name, once
// the run ends.
func TestDetailSinkPublishesAfterACrashBetweenLinkAndCommit(t *testing.T) {
	f := newDetailFixture(t, 20)
	root := t.TempDir()
	crashed := newAgentBenchmarkDetailSink(root, &failingCommits{Store: f.store, failures: 1}, nil, slog.New(slog.DiscardHandler))
	f.send(crashed, f.agentChunks(t, 400)...)
	linked, _ := filepath.Glob(filepath.Join(root, "run-*.jsonl.gz"))
	if len(linked) != 1 {
		t.Fatalf("published names after the crash: %v", linked)
	}
	restarted := f.sink(t, root) // the run is still running: staging stays
	if staged := dotFiles(t, root); len(staged) != 1 || f.point(t).DetailPath != "" {
		t.Fatalf("restart settled a running run: staging=%v path=%q", staged, f.point(t).DetailPath)
	}
	f.end(t, restarted)
	if path := f.point(t).DetailPath; path != filepath.Base(linked[0]) || f.warned(t) || len(dotFiles(t, root)) != 0 {
		t.Fatalf("path=%q want %q warned=%v left=%v", path, linked[0], f.warned(t), dotFiles(t, root))
	}
	if records, truncated := readDetail(t, linked[0]); records != 400 || truncated {
		t.Fatalf("records=%d truncated=%v", records, truncated)
	}
}

// A chunk this member fails to write itself (here the staging file stops
// being writable after chunk 0, as a full disk would refuse it) is a gap of
// its own making: the prefix is kept as truncated, and the point is not
// reported as having missing parts.
func TestDetailSinkOwnWriteFailureIsNotMissingParts(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the file permission this test relies on")
	}
	f := newDetailFixture(t, 20)
	root := t.TempDir()
	chunks := f.agentChunks(t, 400)
	sink := f.sink(t, root)
	f.send(sink, chunks[0])
	staged := benchexec.DetailStagingPath(root, f.run.ID, 1)
	if err := os.Chmod(staged, 0o400); err != nil {
		t.Fatal(err)
	}
	f.send(sink, chunks[1:]...)
	records, truncated := readDetail(t, filepath.Join(root, f.point(t).DetailPath))
	if records == 0 || !truncated || f.warned(t) || len(dotFiles(t, root)) != 0 {
		t.Fatalf("records=%d truncated=%v warned=%v left=%v", records, truncated, f.warned(t), dotFiles(t, root))
	}
}

// During a rolling upgrade an older member may register the fragment it held
// under the old fixed name. It is no detail: this member still publishes its
// prefix over it and records the warning.
func TestDetailSinkReplacesAnOlderMembersFragment(t *testing.T) {
	f := newDetailFixture(t, 20)
	// The older member wrote its own data directory into the reference; the
	// fragment is here under the name.
	root, old := t.TempDir(), filepath.Join(t.TempDir(), "benchmark-artifacts")
	chunks := f.agentChunks(t, 400)
	sink := f.sink(t, root)
	f.send(sink, chunks[:2]...)
	fixed := fmt.Sprintf("run-%d-point-1.jsonl.gz", f.run.ID)
	fragment := filepath.Join(old, fixed)
	if err := os.WriteFile(filepath.Join(root, fixed), chunks[2].DetailChunk, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetBenchmarkPointDetail(f.run.TenantID, f.run.ID, 1, fragment); err != nil {
		t.Fatal(err)
	}
	sink.NodeLeft(f.node)
	point := f.point(t)
	records, truncated := readDetail(t, filepath.Join(root, point.DetailPath))
	if filepath.Base(point.DetailPath) != point.DetailPath || point.DetailPath == fixed || records == 0 || !truncated || !f.warned(t) {
		t.Fatalf("path=%q records=%d truncated=%v warned=%v", point.DetailPath, records, truncated, f.warned(t))
	}
	// A published name is kept even when its bytes live on another member.
	elsewhere := filepath.Join(old, fmt.Sprintf("run-%d-point-1-%s.jsonl.gz", f.run.ID, strings.Repeat("ab", 32)))
	if err := f.store.SetBenchmarkPointDetail(f.run.TenantID, f.run.ID, 1, elsewhere); err != nil {
		t.Fatal(err)
	}
	f.send(sink, chunks[:2]...)
	sink.NodeLeft(f.node)
	if path := f.point(t).DetailPath; path != elsewhere || len(dotFiles(t, root)) != 0 {
		t.Fatalf("a published reference was replaced: %q left=%v", path, dotFiles(t, root))
	}
}
