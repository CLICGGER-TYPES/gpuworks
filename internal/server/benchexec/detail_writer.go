package benchexec

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
	benchmeta "gpuworks.ai/gpuworks/pkg/bench"
	"gpuworks.ai/gpuworks/pkg/bench/loadgen"
)

// DetailWriter writes a server-origin point's detail to its staging file
// and publishes it on Close (ADR 0118 decision 4). Close answers the
// published name, which is what the point references.
type DetailWriter struct {
	mu        sync.Mutex
	file      *os.File
	gz        *gzip.Writer
	cw        *limitedWriter
	root      string
	staged    string
	published string
	closed    bool
	sealed    bool
	runID     uint
	seq       int
}

type limitedWriter struct {
	w         io.Writer
	n, max    int64
	truncated bool
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if w.truncated || w.n+int64(len(p)) > w.max {
		w.truncated = true
		// Records are all-or-nothing: a partial JSON line would make the retained
		// artifact unusable. Report the input consumed so callers can seal it with
		// an explicit marker and still close the gzip stream cleanly.
		return len(p), nil
	}
	n, err := w.w.Write(p)
	w.n += int64(n)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	return n, err
}

func NewDetailWriter(root string, runID uint, seq int, keep bool, capMB int) (*DetailWriter, error) {
	if !keep || root == "" {
		return nil, nil
	}
	if capMB <= 0 {
		capMB = benchmeta.DefaultDetailCapMB
	}
	if capMB > benchmeta.MaxDetailCapMB {
		capMB = benchmeta.MaxDetailCapMB
	}
	if err := os.MkdirAll(root, 0755); err != nil {
		return nil, err
	}
	staged := DetailStagingPath(root, runID, seq)
	f, err := os.Create(staged)
	if err != nil {
		return nil, err
	}
	gz := gzip.NewWriter(f)
	cw := &limitedWriter{w: gz, max: int64(capMB)*1024*1024 - 4096}
	return &DetailWriter{file: f, cw: cw, gz: gz, root: root, staged: staged, runID: runID, seq: seq}, nil
}

func (d *DetailWriter) Add(r loadgen.Result) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.sealed {
		return
	}
	record := loadgen.NewDetailRecord(r)
	record.RunID, record.PointSeq = d.runID, d.seq
	b, _ := json.Marshal(record)
	b = append(b, '\n')
	if _, err := d.cw.Write(b); err != nil {
		d.sealed = true
		return
	}
	if d.cw.truncated {
		_, _ = d.gz.Write([]byte(benchmarkDetailTruncatedMarker))
		d.sealed = true
	}
}

func (d *DetailWriter) Close() (string, error) {
	return d.CloseKept(context.Background(), nil)
}

// CloseKept closes the gzip stream, publishes the staged detail file, and
// registers it through materials before returning the published name that the
// point references (ADR 0148 decision 4, ADR 0118 decision 12). If Keep fails,
// it returns an empty name and the error so no point row commits an unkept
// reference.
func (d *DetailWriter) CloseKept(ctx context.Context, materials *memberdata.Materials) (string, error) {
	if d == nil {
		return "", nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return d.published, nil
	}
	d.closed = true
	err := d.gz.Close()
	if e := d.file.Close(); err == nil {
		err = e
	}
	if err != nil {
		_ = os.Remove(d.staged)
		return "", err
	}
	published, err := PublishDetail(d.root, d.runID, d.seq, d.staged)
	_ = os.Remove(d.staged)
	if err != nil {
		return "", err
	}
	if err := KeepPublishedDetail(ctx, materials, published); err != nil {
		return "", err
	}
	// The point references the name alone: every member resolves it in its
	// own artifact directory (ADR 0118 decision 12).
	d.published = filepath.Base(published)
	return d.published, nil
}

// Discard closes an unpublished writer and removes its staging file without
// publishing it. It is a no-op if Close or Discard already ran.
func (d *DetailWriter) Discard() {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	d.closed = true
	_ = d.gz.Close()
	_ = d.file.Close()
	_ = os.Remove(d.staged)
}
