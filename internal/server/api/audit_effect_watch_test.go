package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// effectWatch records what the server does from the moment a route's handler
// begins (its write ledger opens; the caller's session is renewed before that)
// until the next reset, so work the handler leaves running is seen too.
type effectWatch struct {
	mu  sync.Mutex
	ran bool

	writes   []string // tables written, or the statement when it is raw SQL
	commits  int
	nodes    []string // calls to a node, by the dependency that made them
	requests []string // outbound requests and connections
	lookups  []string // DNS servers asked
}

func (w *effectWatch) record(into *[]string, what string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ran {
		*into = append(*into, what)
	}
}

func (w *effectWatch) reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ran, w.commits = false, 0
	w.writes, w.nodes, w.requests, w.lookups = nil, nil, nil, nil
}

// settleLimit bounds how long work a handler left running may take.
const settleLimit = 20 * time.Second

// during runs serve and waits for the goroutines it started to end, so that
// what they do is recorded. One that does not end fails the test: what it does
// later cannot be seen.
func (w *effectWatch) during(t *testing.T, serve func()) {
	t.Helper()
	w.reset()
	before := goroutines()
	serve()
	deadline := time.Now().Add(settleLimit)
	for {
		var left []string
		for id, stack := range goroutines() {
			if _, had := before[id]; !had {
				left = append(left, stack)
			}
		}
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("work the handler started still runs after %v:\n%s", settleLimit, strings.Join(left, "\n\n"))
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// goroutines are the stacks of the running goroutines by id, without those the
// standard library keeps for a connection or a database handle.
func goroutines() map[string]string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	out := map[string]string{}
	for stack := range strings.SplitSeq(string(buf), "\n\n") {
		_, creator, _ := strings.Cut(stack, "\ncreated by ")
		if strings.HasPrefix(creator, "net/http.") || strings.HasPrefix(creator, "net/http/httptest.") || strings.HasPrefix(creator, "database/sql.") {
			continue
		}
		id, _, _ := strings.Cut(strings.TrimPrefix(stack, "goroutine "), " ")
		out[id] = stack
	}
	return out
}

// watchEffects watches the ledgers and the process's own ways out: the default
// transport, which the outbound clients clone, and the default resolver. A
// store and the calls to nodes are watched apart (watchStore, watchNodes).
func watchEffects(t *testing.T) *effectWatch {
	t.Helper()
	w := &effectWatch{}
	t.Cleanup(rpccontext.ObserveLedgers(rpccontext.LedgerObserver{
		Opened: func(*rpccontext.Ledger) { w.mu.Lock(); w.ran = true; w.mu.Unlock() },
		Sent: func(_ context.Context, s rpccontext.Send) {
			switch s {
			case rpccontext.CommitSend:
				w.mu.Lock()
				if w.ran {
					w.commits++
				}
				w.mu.Unlock()
			case rpccontext.RPCSend:
				w.record(&w.nodes, "a call counted as changing a node")
			default:
				w.record(&w.requests, "a request counted as a call")
			}
		},
		Requested: func(req *http.Request) { w.record(&w.requests, req.Method+" "+req.URL.Host) },
	}))
	transport, resolver := http.DefaultTransport, net.DefaultResolver
	counting := transport.(*http.Transport).Clone()
	counting.DisableKeepAlives = true // each request dials, so each is seen
	dialer := &net.Dialer{}
	counting.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		w.record(&w.requests, "dial "+address)
		return dialer.DialContext(ctx, network, address)
	}
	http.DefaultTransport = counting
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(_ context.Context, _, address string) (net.Conn, error) {
		w.record(&w.lookups, address)
		return nil, errors.New("no DNS in this test")
	}}
	t.Cleanup(func() { http.DefaultTransport, net.DefaultResolver = transport, resolver })
	return w
}

// watchStore records every statement of st that writes.
func (w *effectWatch) watchStore(t *testing.T, st *store.Store) {
	t.Helper()
	db := st.DB()
	name := "audit-exempt:" + t.Name()
	table := func(tx *gorm.DB) { w.record(&w.writes, tx.Statement.Table) }
	statement := func(tx *gorm.DB) {
		sql := strings.TrimSpace(tx.Statement.SQL.String())
		switch verb, _, _ := strings.Cut(strings.ToUpper(sql), " "); verb {
		case "", "SELECT", "PRAGMA", "EXPLAIN", "SAVEPOINT", "RELEASE", "ROLLBACK":
		case "WITH":
			for _, change := range []string{"INSERT ", "UPDATE ", "DELETE ", "REPLACE "} {
				if strings.Contains(strings.ToUpper(sql), change) {
					w.record(&w.writes, sql)
					return
				}
			}
		default:
			w.record(&w.writes, sql)
		}
	}
	for _, err := range []error{
		db.Callback().Create().Before("gorm:create").Register(name, table),
		db.Callback().Update().Before("gorm:update").Register(name, table),
		db.Callback().Delete().Before("gorm:delete").Register(name, table),
		db.Callback().Raw().After("gorm:raw").Register(name, statement),
		db.Callback().Query().After("gorm:query").Register(name, statement),
		db.Callback().Row().After("gorm:row").Register(name, statement),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
}

// watchNodes records every call to a node made through a function of d, a read
// included, and supplies the functions and the sync and streams d lacks, so a
// handler that skips a missing one is caught too. The other interfaces that
// reach a node are covered by the route's class (route_sessions.go), which
// make check-architecture proves from the source.
func (w *effectWatch) watchNodes(d *Deps) {
	for key, group := range depsMemberGroups {
		if group != memberCall || key == "AgentConnect" {
			continue
		}
		field, ok := depsFunc(d, key)
		if !ok {
			continue
		}
		next := reflect.ValueOf(field.Interface())
		field.Set(reflect.MakeFunc(field.Type(), func(args []reflect.Value) []reflect.Value {
			w.record(&w.nodes, key)
			if !next.IsNil() {
				return next.Call(args)
			}
			out := make([]reflect.Value, field.Type().NumOut())
			for i := range out {
				out[i] = reflect.New(field.Type().Out(i)).Elem()
				if out[i].Type() == reflect.TypeFor[error]() {
					out[i].Set(reflect.ValueOf(errNoNode))
				}
			}
			return out
		}))
	}
	call := func(string) { w.record(&w.nodes, "NodeSync") }
	d.NodeSync = nodeSyncCallbacks{
		full: func(uuid string) error { call(uuid); return errNoNode }, request: call, network: call, redial: call,
		kube: func(uint) { call("") },
	}
	d.NodeStreams = watchedStreams{w}
}

var errNoNode = errors.New("node not connected")

// depsFunc is the function field of d named by a key of depsMemberGroups, one
// level of hook struct deep.
func depsFunc(d *Deps, key string) (reflect.Value, bool) {
	at := reflect.ValueOf(d).Elem()
	for _, name := range strings.Split(key, ".") {
		if at.Kind() != reflect.Struct {
			return at, false
		}
		if at = at.FieldByName(name); !at.IsValid() {
			return at, false
		}
	}
	return at, at.Kind() == reflect.Func && at.CanSet()
}

type watchedStreams struct{ w *effectWatch }

func (s watchedStreams) opened() error {
	s.w.record(&s.w.nodes, "NodeStreams")
	return errNoNode
}
func (s watchedStreams) OpenLogtail(context.Context, string, string) (net.Conn, error) {
	return nil, s.opened()
}
func (s watchedStreams) OpenLargeFileRead(context.Context, string, string) (net.Conn, error) {
	return nil, s.opened()
}
func (s watchedStreams) DataLaneAttached(string) bool                { return false }
func (s watchedStreams) AwaitDataLane(context.Context, string) error { return s.opened() }
func (s watchedStreams) UploadStorageFile(context.Context, string, proto.StreamHeader, io.Reader) (proto.StorageFilesStatus, error) {
	return proto.StorageFilesStatus{}, s.opened()
}
func (s watchedStreams) OpenStorageDownload(context.Context, string, proto.StreamHeader) (proto.StorageDownloadHead, io.ReadCloser, error) {
	return proto.StorageDownloadHead{}, nil, s.opened()
}

// problems is what the handler did that e does not allow. Inference reaches
// nodes by its nature; no other category may, not even to read.
func (w *effectWatch) problems(e auditExemption) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	if !w.ran {
		out = append(out, "the handler did not run")
	}
	for _, written := range w.writes {
		if !slices.Contains(e.writes, written) {
			out = append(out, "it wrote "+written)
		}
	}
	if w.commits != 0 && len(e.writes) == 0 {
		out = append(out, fmt.Sprintf("it committed %d times", w.commits))
	}
	if e.category != auditDataPlane {
		for _, node := range w.nodes {
			out = append(out, "it called a node: "+node)
		}
	}
	if !e.fetches {
		for _, request := range w.requests {
			out = append(out, "it sent a request: "+request)
		}
	}
	if !e.resolves && !e.fetches && len(w.lookups) != 0 {
		out = append(out, fmt.Sprintf("it asked DNS %d times", len(w.lookups)))
	}
	return out
}

// auditExemptionProblems is what is wrong with an entry of auditExemptRoutes
// by itself: an exception its category may not have.
func auditExemptionProblems(e auditExemption) []string {
	var problems []string
	if strings.TrimSpace(e.reason) == "" {
		problems = append(problems, "it has no reason")
	}
	switch e.category {
	case auditProbeOrHealth, auditDataPlane, auditSessionChunk, auditAgentTelemetry, auditSessionKeepAlive:
	case auditReadOnlyCompute, auditRetiredRoute, auditNarrowSkip:
		if len(e.writes) != 0 || e.fetches {
			problems = append(problems, "a "+string(e.category)+" writes nothing and reads nothing outside")
		}
	default:
		problems = append(problems, "its category is not one of the closed set")
	}
	return problems
}
