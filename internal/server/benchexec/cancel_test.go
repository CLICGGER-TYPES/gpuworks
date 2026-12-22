package benchexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var (
	_ CancelRuns = (*store.TenantStore)(nil)
	_ DeleteRuns = (*store.TenantStore)(nil)
	_ Executions = (*Executor)(nil)
)

var errDisk = errors.New("disk I/O error")

// runRequestKey marks the context of the request under test.
type runRequestKey struct{}

func runRequest(t *testing.T) context.Context {
	return context.WithValue(t.Context(), runRequestKey{}, true)
}

// runsFake is run 7 with its points: what the cancel and the delete read,
// write, call and sync through. It answers a run it does not hold as the
// store does, with store.ErrNotFound. calls is every step in order; one that
// takes a context and was handed another than the request's says so. onSync
// sees what is left when the node is told.
type runsFake struct {
	run    store.BenchmarkRun
	gone   bool
	points []store.BenchmarkPoint
	calls  []string
	reads  int

	readErr, rereadErr, pointsErr, writeErr, stopErr, callErr, syncErr error // rereadErr: every read after the first

	ack    string
	onSync func()
}

func newRunsFake(state, origin string) *runsFake {
	return &runsFake{
		run: store.BenchmarkRun{ID: 7, Name: "chat", State: state, LoadOrigin: origin},
		ack: `{"id":7,"state":"canceled","running":false}`,
	}
}

func (f *runsFake) step(name string) { f.calls = append(f.calls, name) }

func (f *runsFake) stepIn(ctx context.Context, name string) {
	if ctx.Value(runRequestKey{}) == nil {
		name += " outside the request"
	}
	f.step(name)
}

func (f *runsFake) wantCalls(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(f.calls, want) {
		t.Fatalf("steps = %q, want %q", f.calls, want)
	}
}

func (f *runsFake) GetBenchmarkRun(id uint) (*store.BenchmarkRun, error) {
	f.step("read")
	f.reads++
	// The store answers a failed read with an empty run beside the error.
	switch {
	case f.readErr != nil:
		return &store.BenchmarkRun{}, f.readErr
	case f.rereadErr != nil && f.reads > 1:
		return &store.BenchmarkRun{}, f.rereadErr
	case f.gone || id != f.run.ID:
		return nil, store.ErrNotFound
	}
	run := f.run
	return &run, nil
}

func (f *runsFake) CancelBenchmarkRun(id uint, reason string) error {
	f.step("cancel: " + reason)
	switch {
	case f.writeErr != nil:
		return f.writeErr
	case f.gone || id != f.run.ID:
		return store.ErrNotFound
	}
	f.run.State, f.run.Error = "canceled", reason
	return nil
}

func (f *runsFake) ListBenchmarkPoints(runID uint) ([]store.BenchmarkPoint, error) {
	f.step("points")
	if f.pointsErr != nil {
		return nil, f.pointsErr
	}
	if f.gone || runID != f.run.ID {
		return nil, nil
	}
	return slices.Clone(f.points), nil
}

func (f *runsFake) DeleteBenchmarkRun(id uint) error {
	f.step("delete")
	switch {
	case f.writeErr != nil:
		return f.writeErr
	case f.gone || id != f.run.ID:
		return store.ErrNotFound
	case store.BenchmarkRunOpen(f.run.State):
		return store.ErrBenchmarkActive
	}
	f.gone, f.points = true, nil
	return nil
}

func (f *runsFake) Cancel(id uint) error {
	f.step(fmt.Sprintf("stop %d", id))
	return f.stopErr
}

func (f *runsFake) call(ctx context.Context, uuid, method string, params any) (json.RawMessage, error) {
	name := fmt.Sprintf("call %s %s %+v", uuid, method, params)
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > CancelTimeout {
		name += " without the limit"
	}
	f.stepIn(ctx, name)
	if f.callErr != nil {
		return nil, f.callErr
	}
	return json.RawMessage(f.ack), nil
}

func (f *runsFake) SyncNodeContext(ctx context.Context, uuid string) error {
	f.stepIn(ctx, "sync "+uuid)
	if f.onSync != nil {
		f.onSync()
	}
	return f.syncErr
}

func (f *runsFake) canceler() *Canceler { return NewCanceler(f, f, f.call, f) }

// wantKind checks a refusal: its Kind and its cause, which is its whole text.
func wantKind(t *testing.T, err error, kind Kind, cause error) {
	t.Helper()
	if err == nil || KindOf(err) != kind || !errors.Is(err, cause) || err.Error() != cause.Error() {
		t.Fatalf("refused with %v (kind %d), want %v (kind %d)", err, KindOf(err), cause, kind)
	}
}

var callNode1 = fmt.Sprintf("call node-1 %s %+v", proto.RPCBenchCancel, proto.BenchmarkCancelParams{ID: 7})

// The cancellation is written, then whatever executes the run is asked to
// stop, then the run is read again: that is the run returned. A finished run
// is returned as it is after the one read.
func TestCancelOrder(t *testing.T) {
	const write = "cancel: canceled by user"
	for _, tc := range []struct {
		state, origin string
		edit          func(*runsFake)
		calls         []string
	}{
		{"done", "server", nil, []string{"read"}},
		{"failed", "node-1", nil, []string{"read"}},
		{"canceled", "node-1", nil, []string{"read"}},
		{"queued", "server", nil, []string{"read", write, "read"}},
		{"queued", "node-1", nil, []string{"read", write, "read"}},
		{"pending", "server", nil, []string{"read", write, "stop 7", "read"}},
		{"running", "server", nil, []string{"read", write, "stop 7", "read"}},
		{"pending", "node-1", nil, []string{"read", write, callNode1, "sync node-1", "read"}},
		{"running", "node-1", nil, []string{"read", write, callNode1, "sync node-1", "read"}},
		{"running", "node-1", func(f *runsFake) { f.syncErr = errDisk }, []string{"read", write, callNode1, "sync node-1", "read"}},
	} {
		t.Run(tc.state+" on "+tc.origin, func(t *testing.T) {
			f := newRunsFake(tc.state, tc.origin)
			if tc.edit != nil {
				tc.edit(f)
			}
			run, err := f.canceler().Cancel(runRequest(t), 7)
			if err != nil {
				t.Fatal(err)
			}
			f.wantCalls(t, tc.calls...)
			if !reflect.DeepEqual(*run, f.run) || store.BenchmarkRunOpen(run.State) {
				t.Fatalf("returned %+v, want the run as it is now, %+v", *run, f.run)
			}
			if len(tc.calls) == 1 && run.State != tc.state {
				t.Fatalf("a finished run went from %s to %s", tc.state, run.State)
			}
		})
	}
}

// A server that executes no run confirms the stop of one; without a node
// sync the call alone stops a node's.
func TestCancelWithoutExecutionsOrSync(t *testing.T) {
	f := newRunsFake("running", "server")
	if _, err := NewCanceler(f, nil, nil, nil).Cancel(runRequest(t), 7); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, "read", "cancel: canceled by user", "read")
	f = newRunsFake("running", "node-1")
	if _, err := NewCanceler(f, nil, f.call, nil).Cancel(runRequest(t), 7); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, "read", "cancel: canceled by user", callNode1, "read")
}

func TestCancelStoreFailures(t *testing.T) {
	const write = "cancel: canceled by user"
	for _, tc := range []struct {
		name  string
		id    uint
		edit  func(*runsFake)
		kind  Kind
		cause error
		calls []string
	}{
		{"missing", 99, func(*runsFake) {}, KindNotFound, store.ErrNotFound, []string{"read"}},
		{"unreadable", 7, func(f *runsFake) { f.readErr = errDisk }, KindNotFound, errDisk, []string{"read"}},
		{"failed write", 7, func(f *runsFake) { f.writeErr = errDisk }, KindInternal, errDisk, []string{"read", write}},
		{"deleted before the write", 7, func(f *runsFake) { f.writeErr = store.ErrNotFound }, KindInternal, store.ErrNotFound, []string{"read", write}},
		{"unreadable afterwards", 7, func(f *runsFake) { f.rereadErr = errDisk }, KindInternal, errDisk, []string{"read", write, callNode1, "sync node-1", "read"}},
		{"unreadable after an unconfirmed stop", 7, func(f *runsFake) { f.rereadErr, f.callErr = errDisk, errors.New("node offline") }, KindInternal, errDisk, []string{"read", write, callNode1, "sync node-1", "read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunsFake("running", "node-1")
			tc.edit(f)
			run, err := f.canceler().Cancel(runRequest(t), tc.id)
			if run != nil {
				t.Fatalf("a refused cancel returned %+v", run)
			}
			wantKind(t, err, tc.kind, tc.cause)
			f.wantCalls(t, tc.calls...)
		})
	}
}

// A stop that is not confirmed is reported after the run was canceled, the
// node synced and the run read again. A refused call is told in the text
// alone: its refusal must not reach the caller, which would answer it with
// a 503.
func TestCancelUnconfirmed(t *testing.T) {
	const invalid = "agent node-1 returned an invalid cancellation acknowledgement for benchmark 7"
	refusal := messages.Persistent("NODE_SESSION_RECONNECTING", nil, "the node is reconnecting")
	for _, tc := range []struct {
		name, origin string
		edit         func(*runsFake)
		noCall       bool
		detail       string
	}{
		{name: "server", origin: "server", edit: func(f *runsFake) { f.stopErr = errors.New("server execution did not stop within 10s") }, detail: "server execution did not stop within 10s"},
		{name: "no calls", origin: "node-1", noCall: true, detail: "agent cancellation RPC unavailable"},
		{name: "failed call", origin: "node-1", edit: func(f *runsFake) { f.callErr = errDisk }, detail: "agent node-1: disk I/O error"},
		{name: "refused call", origin: "node-1", edit: func(f *runsFake) { f.callErr = refusal }, detail: "agent node-1: the node is reconnecting"},
		{name: "not JSON", origin: "node-1", edit: func(f *runsFake) { f.ack = `{"id":7` }, detail: "agent node-1 returned invalid cancellation acknowledgement: unexpected end of JSON input"},
		{name: "another run", origin: "node-1", edit: func(f *runsFake) { f.ack = `{"id":8,"state":"canceled"}` }, detail: invalid},
		{name: "another state", origin: "node-1", edit: func(f *runsFake) { f.ack = `{"id":7,"state":"done"}` }, detail: invalid},
		{name: "still running", origin: "node-1", edit: func(f *runsFake) { f.ack = `{"id":7,"state":"canceled","running":true}` }, detail: invalid},
		{name: "empty", origin: "node-1", edit: func(f *runsFake) { f.ack = `{}` }, detail: invalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunsFake("running", tc.origin)
			if tc.edit != nil {
				tc.edit(f)
			}
			canceler := f.canceler()
			steps := []string{"read", "cancel: canceled by user"}
			switch {
			case tc.origin == "server":
				steps = append(steps, "stop 7", "read")
			case tc.noCall:
				canceler = NewCanceler(f, f, nil, f)
				steps = append(steps, "sync node-1", "read")
			default:
				steps = append(steps, callNode1, "sync node-1", "read")
			}
			_, err := canceler.Cancel(runRequest(t), 7)
			var product *messages.ProductError
			if KindOf(err) != KindInternal || !errors.As(err, &product) || product.Code() != messages.ErrorBenchmarkCancelUnconfirmed {
				t.Fatalf("refused with %v, want %s", err, messages.ErrorBenchmarkCancelUnconfirmed)
			}
			if want := map[string]any{"run_id": uint(7), "detail": tc.detail}; !reflect.DeepEqual(product.Params(), want) {
				t.Fatalf("params = %v, want %v", product.Params(), want)
			}
			if want := "benchmark 7 was marked canceled, but execution stop was not confirmed: " + tc.detail; err.Error() != want {
				t.Fatalf("text = %q, want %q", err, want)
			}
			var refused *messages.Refusal
			if errors.As(err, &refused) {
				t.Fatalf("the error carries the refusal %s", refused.Code())
			}
			f.wantCalls(t, steps...)
			if f.run.State != "canceled" {
				t.Fatalf("state = %s, want canceled", f.run.State)
			}
		})
	}
}

// An error that names no Kind is the server's own.
func TestKindOfAPlainErrorIsInternal(t *testing.T) {
	if got := KindOf(errDisk); got != KindInternal {
		t.Fatalf("kind = %d, want %d", got, KindInternal)
	}
}

// names is what is left in dir, sorted.
func names(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		out = append(out, entry.Name())
	}
	return strings.Join(out, " ")
}
