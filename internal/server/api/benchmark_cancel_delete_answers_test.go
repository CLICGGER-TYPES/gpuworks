package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// benchmarkAnswers is a store of recorded runs and the handlers that cancel
// and delete them. The statement broken names ("read runs", "delete points")
// fails; writes lists the updates and deletes that were tried.
type benchmarkAnswers struct {
	h      *apiHandlers
	st     *store.Store
	broken string
	writes []string
}

func newBenchmarkAnswers(t *testing.T) *benchmarkAnswers {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := &benchmarkAnswers{st: st}
	// Reaching a node or an executor the case did not name fails the test.
	f.h = &apiHandlers{d: Deps{
		Store:    st,
		NodeSync: nodeSyncCallbacks{},
		CallNode: func(_ context.Context, uuid, method string, _ any) (json.RawMessage, error) {
			t.Errorf("unexpected call of %s on %s", method, uuid)
			return nil, errors.New("unexpected call")
		},
		Benchmarks: BenchmarkHooks{ArtifactDir: benchmarkArtifactDir(t), Executions: benchmarkStop(func(id uint) error {
			t.Errorf("unexpected stop of run %d", id)
			return nil
		})},
	}}
	const name = "test:benchmark_answers"
	on := func(statement string) func(*gorm.DB) {
		return func(tx *gorm.DB) {
			table, ok := strings.CutPrefix(tx.Statement.Table, "benchmark_")
			if !ok {
				return
			}
			step := statement + " " + table
			if statement != "read" {
				f.writes = append(f.writes, step)
			}
			if step == f.broken {
				_ = tx.AddError(errors.New("injected " + step + " failure"))
			}
		}
	}
	callbacks := st.DB().Callback()
	if err := errors.Join(
		callbacks.Query().Before("gorm:query").Register(name, on("read")),
		callbacks.Update().Before("gorm:update").Register(name, on("update")),
		callbacks.Delete().Before("gorm:delete").Register(name, on("delete")),
	); err != nil {
		t.Fatal(err)
	}
	return f
}

// benchmarkStop is the server-side executor's stop of a run.
type benchmarkStop func(id uint) error

func (s benchmarkStop) Cancel(id uint) error { return s(id) }

func (f *benchmarkAnswers) run(t *testing.T, state, origin string) uint {
	t.Helper()
	run, err := f.st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{Name: "answers", TargetKind: "external", LoadOrigin: origin, State: state}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	f.writes = nil
	return run.ID
}

func (f *benchmarkAnswers) state(t *testing.T, id uint) string {
	t.Helper()
	run, err := f.st.GetBenchmarkRun(id)
	if err != nil {
		t.Fatal(err)
	}
	return run.State
}

func (f *benchmarkAnswers) cancel(id uint) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	f.h.cancelBenchmark(rec, withID(httptest.NewRequest(http.MethodPost, "/", nil), id))
	return rec
}

func (f *benchmarkAnswers) delete(id uint) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	f.h.deleteBenchmark(rec, withID(httptest.NewRequest(http.MethodDelete, "/", nil), id))
	return rec
}

func wantBenchmarkRun(t *testing.T, rec *httptest.ResponseRecorder, id uint, state, reason string) {
	t.Helper()
	var got benchmarkDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	if rec.Code != http.StatusOK || got.ID != id || got.State != state || got.Error != reason || got.CanCancel || !got.CanDelete || !got.Ended {
		t.Fatalf("answer = %d %s, want 200 with run %d %s (%q)", rec.Code, rec.Body, id, state, reason)
	}
}

func wantBenchmarkRefusal(t *testing.T, rec *httptest.ResponseRecorder, status int, want benchmarkRefusal) {
	t.Helper()
	if got := decodeBenchmarkRefusal(t, rec); rec.Code != status || !reflect.DeepEqual(got, want) {
		t.Fatalf("answer = %d %s, want %d %+v", rec.Code, rec.Body, status, want)
	}
}

// A finished run is answered as it is, with nothing written and nobody
// asked to stop; canceling a queued one is the write alone.
func TestCancelBenchmarkThatNothingExecutes(t *testing.T) {
	f := newBenchmarkAnswers(t)
	for _, origin := range []string{"server", "node-1"} {
		for _, state := range []string{"done", "failed", "canceled"} {
			id := f.run(t, state, origin)
			wantBenchmarkRun(t, f.cancel(id), id, state, "")
			if len(f.writes) != 0 {
				t.Fatalf("canceling a %s run wrote %q", state, f.writes)
			}
		}
		id := f.run(t, "queued", origin)
		wantBenchmarkRun(t, f.cancel(id), id, "canceled", "canceled by user")
	}
	// A server that executes no run has none to stop, one without a node
	// sync none to send.
	f.h.d.Benchmarks.Executions, f.h.d.NodeSync = nil, nil
	id := f.run(t, "running", "server")
	wantBenchmarkRun(t, f.cancel(id), id, "canceled", "canceled by user")
	f.h.d.CallNode = func(context.Context, string, string, any) (json.RawMessage, error) {
		return json.Marshal(proto.BenchmarkCancelResult{ID: id, State: "canceled"})
	}
	id = f.run(t, "running", "node-1")
	wantBenchmarkRun(t, f.cancel(id), id, "canceled", "canceled by user")
}

// Any failure to read the run to cancel is a missing one; a cancel that was
// not written stops nothing and tells no node.
func TestCancelBenchmarkStoreFailures(t *testing.T) {
	for _, origin := range []string{"server", "node-1"} {
		f := newBenchmarkAnswers(t)
		id := f.run(t, "running", origin)
		wantBenchmarkRefusal(t, f.cancel(id+100), http.StatusNotFound, benchmarkRefusal{Code: "NOT_FOUND", Error: "not found"})
		f.broken = "read runs"
		wantBenchmarkRefusal(t, f.cancel(id), http.StatusNotFound, benchmarkRefusal{Code: "NOT_FOUND", Error: "injected read runs failure"})
		if len(f.writes) != 0 {
			t.Fatalf("a refused cancel wrote %q", f.writes)
		}
		f.broken = "update runs"
		wantBenchmarkRefusal(t, f.cancel(id), http.StatusInternalServerError, benchmarkRefusal{Code: "INTERNAL_ERROR", Error: "injected update runs failure"})
		f.broken = ""
		if got := f.state(t, id); got != "running" {
			t.Fatalf("a failed cancel left the run %s", got)
		}
	}
}

// The run is marked canceled, then its node is asked to stop it within the
// limit, then the node's desired state is sent whatever the node answered.
// Only an acknowledgement of this run, canceled and no longer running, is a
// stop; anything else is a 500 that says the run is already canceled, never
// a 503, even when the call was refused with one.
func TestCancelBenchmarkOnANode(t *testing.T) {
	refused := messages.Persistent("NODE_SESSION_RECONNECTING", nil, "the node is reconnecting")
	for _, tc := range []struct {
		name    string
		ack     string // %d is the run's id
		callErr error
		noCall  bool
		syncErr error
		detail  string // empty: confirmed
	}{
		{name: "acknowledged", ack: `{"id":%d,"state":"canceled","running":false}`},
		{name: "acknowledged, node not synced", ack: `{"id":%d,"state":"canceled","running":false}`, syncErr: errors.New("node offline")},
		{name: "no calls", noCall: true, detail: "agent cancellation RPC unavailable"},
		{name: "failed call", callErr: errors.New("node offline"), detail: "agent node-1: node offline"},
		{name: "refused call", callErr: refused, detail: "agent node-1: the node is reconnecting"},
		{name: "not JSON", ack: `{"id":%d`, detail: "agent node-1 returned invalid cancellation acknowledgement: unexpected end of JSON input"},
		{name: "another run", ack: `{"id":1%d,"state":"canceled","running":false}`, detail: "agent node-1 returned an invalid cancellation acknowledgement for benchmark %d"},
		{name: "another state", ack: `{"id":%d,"state":"done","running":false}`, detail: "agent node-1 returned an invalid cancellation acknowledgement for benchmark %d"},
		{name: "still running", ack: `{"id":%d,"state":"canceled","running":true}`, detail: "agent node-1 returned an invalid cancellation acknowledgement for benchmark %d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBenchmarkAnswers(t)
			id := f.run(t, "running", "node-1")
			var steps []string
			step := func(name string) { steps = append(steps, name+" when "+f.state(t, id)) }
			f.h.d.CallNode = func(ctx context.Context, uuid, method string, params any) (json.RawMessage, error) {
				step("call " + uuid)
				if method != proto.RPCBenchCancel || params != (proto.BenchmarkCancelParams{ID: id}) {
					t.Errorf("called %s with %#v", method, params)
				}
				if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 10*time.Second {
					t.Errorf("the call may wait until %v (%v), want at most 10s", deadline, ok)
				}
				if tc.callErr != nil {
					return nil, tc.callErr
				}
				return json.RawMessage(fmt.Sprintf(tc.ack, id)), nil
			}
			want := []string{"call node-1 when canceled", "sync node-1 when canceled"}
			if tc.noCall {
				f.h.d.CallNode, want = nil, want[1:]
			}
			f.h.d.NodeSync = nodeSyncCallbacks{full: func(uuid string) error {
				step("sync " + uuid)
				return tc.syncErr
			}}
			rec := f.cancel(id)
			if tc.detail == "" {
				wantBenchmarkRun(t, rec, id, "canceled", "canceled by user")
			} else {
				wantUnconfirmed(t, rec, id, strings.ReplaceAll(tc.detail, "%d", fmt.Sprint(id)))
			}
			if !slices.Equal(steps, want) {
				t.Fatalf("steps = %q, want %q", steps, want)
			}
		})
	}
}

func wantUnconfirmed(t *testing.T, rec *httptest.ResponseRecorder, id uint, detail string) {
	t.Helper()
	wantBenchmarkRefusal(t, rec, http.StatusInternalServerError, benchmarkRefusal{
		Code:   "BENCHMARK_CANCEL_UNCONFIRMED",
		Error:  fmt.Sprintf("benchmark %d was marked canceled, but execution stop was not confirmed: %s", id, detail),
		Params: map[string]any{"run_id": float64(id), "detail": detail},
	})
}

// A run the server executes is marked canceled and then stopped, with no
// node told. The run is read again before the answer: when that fails, it is
// the answer, over a stop that was not confirmed too.
func TestCancelBenchmarkOnTheServer(t *testing.T) {
	f := newBenchmarkAnswers(t)
	stopErr, breaks := error(nil), ""
	f.h.d.Benchmarks.Executions = benchmarkStop(func(id uint) error {
		if got := f.state(t, id); got != "canceled" {
			t.Errorf("stopped while the run is %s", got)
		}
		f.broken = breaks
		return stopErr
	})
	id := f.run(t, "running", "server")
	wantBenchmarkRun(t, f.cancel(id), id, "canceled", "canceled by user")

	stopErr = errors.New("server execution did not stop within 10s")
	id = f.run(t, "running", "server")
	wantUnconfirmed(t, f.cancel(id), id, stopErr.Error())

	breaks = "read runs"
	id = f.run(t, "running", "server")
	wantBenchmarkRefusal(t, f.cancel(id), http.StatusInternalServerError, benchmarkRefusal{Code: "INTERNAL_ERROR", Error: "injected read runs failure"})
	f.broken = ""
	if got := f.state(t, id); got != "canceled" {
		t.Fatalf("state = %s, want it canceled", got)
	}
}

// detail records point seq of run id with its detail file and returns the
// file's path.
func (f *benchmarkAnswers) detail(t *testing.T, id uint, seq int) string {
	t.Helper()
	name := fmt.Sprintf("run-%d-point-%d.jsonl.gz", id, seq)
	path := filepath.Join(f.h.d.Benchmarks.ArtifactDir, name)
	if err := os.WriteFile(path, []byte("detail"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.st.InTenant(store.DefaultTenantID).UpsertBenchmarkPoint(&store.BenchmarkPoint{RunID: id, Seq: seq, State: "done", DetailPath: name}); err != nil {
		t.Fatal(err)
	}
	f.writes = nil
	return path
}

// A delete that is refused or fails removes no file and tells no node. A
// run that cannot be read is a server failure here, unlike in a cancel.
func TestDeleteBenchmarkRefusals(t *testing.T) {
	f := newBenchmarkAnswers(t)
	wantBenchmarkRefusal(t, f.delete(100), http.StatusNotFound, benchmarkRefusal{Code: "NOT_FOUND", Error: "not found"})
	for _, state := range []string{"queued", "pending", "running"} {
		id := f.run(t, state, "node-1")
		path := f.detail(t, id, 1)
		wantBenchmarkRefusal(t, f.delete(id), http.StatusConflict, benchmarkRefusal{Code: "BENCHMARK_ACTIVE", Error: "benchmark is active; cancel it before deleting"})
		if _, err := os.Stat(path); err != nil || len(f.writes) != 0 {
			t.Fatalf("a refused delete of a %s run: file %v, wrote %q", state, err, f.writes)
		}
	}
	id := f.run(t, "done", "node-1")
	path := f.detail(t, id, 1)
	for _, broken := range []string{"read runs", "read points", "delete points", "delete runs"} {
		f.broken = broken
		wantBenchmarkRefusal(t, f.delete(id), http.StatusInternalServerError, benchmarkRefusal{Code: "INTERNAL_ERROR", Error: "injected " + broken + " failure"})
		f.broken = ""
		if got := f.state(t, id); got != "done" {
			t.Fatalf("after a failed %s the run is %s", broken, got)
		}
		if points, err := f.st.InTenant(store.DefaultTenantID).ListBenchmarkPoints(id); err != nil || len(points) != 1 {
			t.Fatalf("after a failed %s: points %+v, %v", broken, points, err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("after a failed %s: %v", broken, err)
		}
	}
}

// The files go once the row is gone, and the node that ran the load is
// synced last. A file that cannot be removed and a node that cannot be
// reached change nothing of the answer; the server's own run syncs nobody.
func TestDeleteBenchmarkOrder(t *testing.T) {
	f := newBenchmarkAnswers(t)
	gone := func(rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
			t.Fatalf("delete = %d %q, want an empty 204", rec.Code, rec.Body)
		}
	}
	id := f.run(t, "done", "server")
	path := f.detail(t, id, 1)
	gone(f.delete(id))
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the detail is still there: %v", err)
	}

	id = f.run(t, "canceled", "node-1")
	stuck, path := f.detail(t, id, 1), f.detail(t, id, 2)
	// A directory with a file in it cannot be removed.
	if err := errors.Join(os.Remove(stuck), os.Mkdir(stuck, 0o700), os.WriteFile(filepath.Join(stuck, "file"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	var synced []string
	f.h.d.NodeSync = nodeSyncCallbacks{full: func(uuid string) error {
		if _, err := f.st.GetBenchmarkRun(id); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("synced while the run is still there (%v)", err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("synced while the detail is still there (%v)", err)
		}
		synced = append(synced, uuid)
		return errors.New("node offline")
	}}
	gone(f.delete(id))
	if !slices.Equal(synced, []string{"node-1"}) {
		t.Fatalf("synced %q, want node-1 once", synced)
	}

	// Without an artifact directory or a node sync the row alone goes.
	f.h.d.NodeSync = nil
	id = f.run(t, "failed", "node-1")
	path = f.detail(t, id, 1)
	f.h.d.Benchmarks.ArtifactDir = ""
	gone(f.delete(id))
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("a delete without an artifact directory touched %v", err)
	}
}
