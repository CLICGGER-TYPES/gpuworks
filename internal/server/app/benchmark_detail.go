package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
	benchmeta "gpuworks.ai/gpuworks/pkg/bench"
)

// benchmarkDetailStore is what the detail sink reads and writes; the store
// implements it.
type benchmarkDetailStore interface {
	GetBenchmarkRun(id uint) (*store.BenchmarkRun, error)
	GetBenchmarkPoint(runID uint, seq int) (*store.BenchmarkPoint, error)
	SetBenchmarkPointDetail(tenant store.TenantID, runID uint, seq int, path string) error
	AddBenchmarkWarning(id uint, warning string) error
}

// agentBenchmarkDetailSink stages the per-request detail chunks of
// agent-origin runs and publishes a point's detail only as a whole stream, or
// as the usable prefix of one with a gap, marked truncated (ADR 0118).
//
// Every chunk but the final one is proto.BenchmarkDetailChunkSize bytes, so a
// staging file of length s × chunk size holds exactly chunks 0..s-1. Chunk s
// is written only at that length; any other chunk is a gap, and every later
// one then mismatches as well. Contiguity is read from the file, not from
// memory: it holds across restarts and needs no other record.
// agentDetailKeepTimeout bounds how long publishing an agent-origin detail
// waits for this member to copy it into its canonical copies and index it.
const agentDetailKeepTimeout = 30 * time.Second

type agentBenchmarkDetailSink struct {
	root      string
	store     benchmarkDetailStore
	materials *memberdata.Materials
	log       *slog.Logger
	mu        sync.Mutex
	// writeFailed holds the points whose contiguous chunk this member failed
	// to write itself (a full disk, say). Their gap is not a missing part, so
	// settling them adds no BENCHMARK_DETAIL_PARTS_MISSING. It is only a
	// classification of this process's own failure: after a restart such a
	// point is settled like any other gap.
	writeFailed map[string]bool
}

// newAgentBenchmarkDetailSink settles what earlier processes or generations
// staged: a finished agent-origin run's staging can receive nothing more.
func newAgentBenchmarkDetailSink(root string, st benchmarkDetailStore, materials *memberdata.Materials, log *slog.Logger) *agentBenchmarkDetailSink {
	if log == nil {
		log = slog.Default()
	}
	d := &agentBenchmarkDetailSink{root: root, store: st, materials: materials, log: log, writeFailed: map[string]bool{}}
	d.settleStaged("", 0, true)
	return d
}

// benchmarkDetailLimits are the run's bound on staged compressed bytes (the
// bound the sink has always applied) and on decompressed bytes when a stream
// is validated or salvaged.
func benchmarkDetailLimits(run *store.BenchmarkRun) (staged, raw int64) {
	capMB := run.DetailCapMB
	if capMB <= 0 {
		capMB = benchmeta.DefaultDetailCapMB
	}
	capMB = min(capMB, benchmeta.MaxDetailCapMB)
	raw = int64(capMB) * 1024 * 1024
	return raw - 4096, raw
}

func benchmarkRunEnded(state string) bool {
	return state == "done" || state == "failed" || state == "canceled"
}

func stagedSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func detailKey(runID uint, seq int) string { return fmt.Sprintf("%d/%d", runID, seq) }

// Handle stages one chunk and, on the final one, settles the point.
func (d *agentBenchmarkDetailSink) Handle(nodeUUID string, st proto.BenchmarkStatus) {
	if d == nil || st.ID == 0 || st.PointIndex <= 0 || st.DetailSeq < 0 {
		return
	}
	run, err := d.store.GetBenchmarkRun(st.ID)
	if err != nil || !run.KeepDetail || run.LoadOrigin != nodeUUID {
		return
	}
	if err := os.MkdirAll(d.root, 0755); err != nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	key := detailKey(st.ID, st.PointIndex)
	staged := benchexec.DetailStagingPath(d.root, st.ID, st.PointIndex)
	if st.DetailSeq == 0 {
		_ = os.Remove(staged)
		delete(d.writeFailed, key)
	}
	limit, _ := benchmarkDetailLimits(run)
	size := stagedSize(staged)
	whole := size == int64(st.DetailSeq)*proto.BenchmarkDetailChunkSize &&
		(st.DetailFinal || len(st.DetailChunk) == proto.BenchmarkDetailChunkSize) &&
		size+int64(len(st.DetailChunk)) <= limit
	if whole && len(st.DetailChunk) > 0 {
		if err := appendChunk(staged, st.DetailChunk); err != nil {
			d.log.Warn("benchmark detail chunk was not written", "run", st.ID, "point", st.PointIndex, "chunk", st.DetailSeq, "err", err)
			d.writeFailed[key] = true
			whole = false
		}
	}
	if st.DetailFinal {
		d.settleLocked(run, st.PointIndex, whole)
	}
}

// appendChunk appends chunk to the staging file. A staging file that is also
// a published name (its publication's reference was never committed) is
// first given its own copy, so appending never changes published bytes
// (ADR 0095 decision 4).
func appendChunk(path string, chunk []byte) error {
	if err := benchexec.DetachDetailStaging(path); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(chunk)
	return errors.Join(err, f.Close())
}

// RunEnded settles the run's staging on this member once its terminal status
// applied: whatever its points staged here receives nothing more, and a whole
// stream left by a failed publication or a crash is published now rather than
// at the next assembly.
func (d *agentBenchmarkDetailSink) RunEnded(nodeUUID string, runID uint) {
	if d != nil && nodeUUID != "" && runID != 0 {
		d.settleStaged(nodeUUID, runID, false)
	}
}

// NodeLeft settles the node's staged points once its session ended because
// this member stopped leading (ADR 0118 decision 5): their remaining chunks
// go to another member.
func (d *agentBenchmarkDetailSink) NodeLeft(nodeUUID string) {
	if d != nil && nodeUUID != "" {
		d.settleStaged(nodeUUID, 0, false)
	}
}

// settleStaged walks the staging files. With node set it settles that node's
// points (only run onlyRun's when it is set); otherwise it removes what no
// longer belongs to a point and settles finished agent-origin runs, leaving
// the staging of runs still in progress (ADR 0118 decision 6). sweep also
// removes crashed writers' temporaries.
func (d *agentBenchmarkDetailSink) settleStaged(node string, onlyRun uint, sweep bool) {
	entries, err := os.ReadDir(d.root)
	if err != nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, entry := range entries {
		runID, seq, staged, temporary := benchexec.ParseDetailStaging(entry.Name())
		path := filepath.Join(d.root, entry.Name())
		if !entry.Type().IsRegular() || (temporary && !sweep) || (!staged && !temporary) || (onlyRun != 0 && runID != onlyRun) {
			continue
		}
		if temporary {
			_ = os.Remove(path)
			continue
		}
		run, err := d.store.GetBenchmarkRun(runID)
		if errors.Is(err, store.ErrNotFound) {
			_ = os.Remove(path)
			continue
		}
		if err != nil || (node != "" && run.LoadOrigin != node) {
			continue
		}
		if sweep {
			if d.pointHasDetail(runID, seq) {
				_ = os.Remove(path)
				continue
			}
			if run.LoadOrigin == "server" || !benchmarkRunEnded(run.State) {
				continue // its writer or its chunks may still come
			}
		}
		d.settleLocked(run, seq, false)
	}
}

// pointHasDetail reports a point whose reference this member must keep: a
// published name (it carries its digest; another member may hold the bytes)
// or a name whose file here is a whole stream. A fixed name an older member
// registered for a fragment it held is not detail (ADR 0118, trade-offs), and
// neither is a reference that does not resolve (ADR 0118 decision 14).
func (d *agentBenchmarkDetailSink) pointHasDetail(runID uint, seq int) bool {
	point, err := d.store.GetBenchmarkPoint(runID, seq)
	if err != nil {
		return false
	}
	path, ok := benchexec.ResolveDetail(d.root, point.DetailPath, runID, seq)
	if !ok {
		return false
	}
	return benchexec.IsPublishedDetailName(filepath.Base(path)) ||
		benchexec.DetailValid(path, int64(benchmeta.MaxDetailCapMB)*1024*1024)
}

// settleLocked publishes point seq's staged detail: as it is when it is a
// whole valid gzip stream, otherwise its usable prefix marked truncated, or
// nothing. whole reports that every chunk up to the final one arrived in
// order. A gap the run's cap explains is a truncation, and so is a chunk this
// member failed to write itself; any other gap, and a contiguous stream that
// fails verification, gets BENCHMARK_DETAIL_PARTS_MISSING, also when no prefix
// is usable. A point that already references detail keeps it. The staging
// file is removed only once what it settles is committed, so a failed write
// is settled again when the run ends or the next sink is assembled.
func (d *agentBenchmarkDetailSink) settleLocked(run *store.BenchmarkRun, seq int, whole bool) {
	staged := benchexec.DetailStagingPath(d.root, run.ID, seq)
	key := detailKey(run.ID, seq)
	limit, raw := benchmarkDetailLimits(run)
	if benchexec.DetailValid(staged, raw) {
		if d.publish(run, seq, staged) {
			_ = os.Remove(staged)
			delete(d.writeFailed, key)
		}
		return
	}
	if d.pointHasDetail(run.ID, seq) {
		_ = os.Remove(staged)
		delete(d.writeFailed, key)
		return
	}
	capped := !whole && stagedSize(staged)+proto.BenchmarkDetailChunkSize > limit
	if !capped && !d.writeFailed[key] {
		if err := d.store.AddBenchmarkWarning(run.ID, proto.BenchmarkWarningDetailPartsMissing); err != nil {
			d.log.Warn("benchmark detail warning was not recorded", "run", run.ID, "point", seq, "err", err)
			return
		}
	}
	salvaged, records, err := benchexec.SalvageDetail(staged, raw)
	if err != nil {
		d.log.Warn("benchmark detail prefix was not salvaged", "run", run.ID, "point", seq, "err", err)
		return
	}
	if salvaged != "" {
		published := d.publish(run, seq, salvaged)
		_ = os.Remove(salvaged)
		if !published {
			return
		}
	}
	_ = os.Remove(staged)
	d.log.Info("benchmark detail incomplete", "run", run.ID, "point", seq, "retained_records", records, "capped", capped, "write_failed", d.writeFailed[key])
	delete(d.writeFailed, key)
}

// publish publishes file as the point's detail, keeps it in this member's
// canonical material copies and replica index (ADR 0148 decision 4), and
// commits the reference, reporting whether every step succeeded. The caller
// still owns file.
func (d *agentBenchmarkDetailSink) publish(run *store.BenchmarkRun, seq int, file string) bool {
	path, err := benchexec.PublishDetail(d.root, run.ID, seq, file)
	if err == nil {
		keepCtx, cancel := context.WithTimeout(context.Background(), agentDetailKeepTimeout)
		err = benchexec.KeepPublishedDetail(keepCtx, d.materials, path)
		cancel()
	}
	if err == nil {
		// The name alone: every member resolves it in its own artifact
		// directory (ADR 0118 decision 12).
		err = d.store.SetBenchmarkPointDetail(run.TenantID, run.ID, seq, filepath.Base(path))
	}
	if err != nil {
		d.log.Warn("benchmark detail was not published", "run", run.ID, "point", seq, "err", err)
		return false
	}
	return true
}
