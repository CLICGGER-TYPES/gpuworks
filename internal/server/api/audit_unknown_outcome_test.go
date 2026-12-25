package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/auditlog/auditlogtest"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// Most routes answer every refusal as an unknown outcome. Only a request that
// had sent something is recorded at once and without limits; one that had sent
// nothing waits and is limited like any refusal, so a script that retries
// against a node that is reconnecting does not write one row a request.
func TestARefusalThatSentNothingIsLimited(t *testing.T) {
	st, memory := auditedStore(t)
	sends := false
	rig := newTokenRigOn(t, st, func(d *Deps) {
		d.Online = func(string) bool { return true }
		d.CallNode = func(ctx context.Context, uuid, _ string, _ any) (json.RawMessage, error) {
			if sends {
				rpccontext.Sending(ctx, rpccontext.RPCSend)
			}
			return nil, messages.NodeSessionReconnectingRefusal(uuid)
		}
	})
	node, err := st.RegisterNode("1", store.HashToken("token"), "1")
	if err != nil {
		t.Fatal(err)
	}
	storage := st.DefaultLocalStorageID()
	if err := st.ApplyStorageStatus(node.ID, proto.StorageStatusReport{Storages: []proto.StorageStatus{
		{ID: storage, State: proto.StorageStateReady, Path: "/var/lib/gpuworks", Writable: true}}}); err != nil {
		t.Fatal(err)
	}
	model, err := st.UpsertModel(&store.Model{Source: "local", SourceID: "org/evict", Revision: "local", Name: "evict", WeightBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	file, err := st.RegisterModelFile(store.FileRef{ModelID: model.ID, StorageID: storage, NodeID: node.ID}, "/models/evict", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	evict := func() {
		t.Helper()
		rec := rig.do(rig.session, http.MethodDelete, fmt.Sprintf("/api/v1/models/%d/nodes/1?file_id=%d&expected_path=/models/evict", model.ID, file.ID), "")
		if rec.Code != http.StatusInternalServerError || answerCode(t, rec) != messages.ErrorClusterWriteOutcomeUnknown {
			t.Fatalf("evict = %d %s", rec.Code, rec.Body)
		}
	}
	const requests, burst = 100, 20
	for range requests {
		evict()
	}
	if n := len(memory.Events()); n != 0 {
		t.Errorf("%d refusals that sent nothing were stored within their requests", n)
	}
	if c, _ := st.AuditCounters(); c.Dropped[store.AuditDropRateLimited] != requests-burst {
		t.Errorf("%d were over the limits, want %d", c.Dropped[store.AuditDropRateLimited], requests-burst)
	}
	sends = true
	evict()
	if n := len(memory.Events()); n != 1 {
		t.Errorf("a refusal after a node call left %d events at once, want one", n)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	got := memory.Events()
	if len(got) != burst+1 {
		t.Errorf("%d events, want %d", len(got), burst+1)
	}
	for _, e := range got {
		if e.Result != auditlog.ResultFailed || e.Code != messages.ErrorClusterWriteOutcomeUnknown || e.Action != "models.delete" {
			t.Errorf("event %+v", e)
		}
	}
}

// What may have taken effect is recorded also when nobody waited for the
// answer, whatever ended it. What sent nothing is not.
func TestAnUnknownOutcomeIsRecordedAfterTheClientLeft(t *testing.T) {
	o := newOutcomeRig(t)
	refused := messages.NodeSessionReconnectingRefusal("n")
	for _, c := range []struct {
		err  error
		sent bool
		want int
	}{{errUnknownOutcome, false, 1}, {refused, true, 2}, {refused, false, 2}, {errors.New("boom"), true, 3}, {errors.New("boom"), false, 3}} {
		gone, leave := context.WithCancel(t.Context())
		rec := httptest.NewRecorder()
		o.serve(rec, o.request(http.MethodPost).WithContext(gone), "/api/v1/priority-classes",
			openLedger(http.MethodPost, "/api/v1/priority-classes", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if c.sent {
					rpccontext.Sending(r.Context(), rpccontext.RPCSend)
				}
				leave()
				writeErr(w, http.StatusInternalServerError, c.err)
			})).ServeHTTP)
		if rec.Body.Len() != 0 {
			t.Errorf("%v: a client that left was answered %s", c.err, rec.Body)
		}
		if n := len(o.memory.Events()); n != c.want {
			t.Errorf("%v, sent %v: %d events so far, want %d", c.err, c.sent, n, c.want)
		}
	}
	unknown := o.left(auditlog.ResultFailed, messages.ErrorClusterWriteOutcomeUnknown)
	wantEvents(t, recorded(t, o.st, o.memory), []auditlog.Event{unknown, unknown, unknown})
}

// A client cannot hide a write by leaving while an extension works on it: the
// core records at once that its outcome is unknown, unless the extension
// reported it or nothing had been sent.
func TestAClientThatLeavesAnExtensionHidesNoWrite(t *testing.T) {
	var leave context.CancelFunc
	x := newExtensionAudit(t, []RouteSpec{
		{Method: "POST", Pattern: "/x/fake/things", Action: "fake.create", Community: true},
		{Method: "POST", Pattern: "/x/fake/chunk", Action: "fake.chunk", Community: true, AuditExempt: AuditedSessionChunk},
	}, dynRoute("POST", "/items", DynamicMember), dynRoute("POST", "/hook", DynamicPublic))
	call := func(path string) []auditlog.Event {
		t.Helper()
		before := len(x.memory.Events())
		req := httptestRequest(http.MethodPost, path, x.member)
		var gone context.Context
		gone, leave = context.WithCancel(t.Context())
		defer leave()
		rec := httptest.NewRecorder()
		x.h.ServeHTTP(rec, req.WithContext(gone))
		if rec.Body.Len() != 0 {
			t.Errorf("%s: a client that left was answered %s", path, rec.Body)
		}
		got := x.memory.Events()[before:]
		for i := range got {
			got[i].At, got[i].RequestID = 0, ""
		}
		return got
	}
	ran := make(chan struct{}, 2)
	x.dyn.serve(func(_ http.ResponseWriter, r *http.Request) {
		leave()
		<-r.Context().Done() // the plugin has the request, and its caller is gone
		ran <- struct{}{}
	})
	unknown := func(action string) []auditlog.Event {
		return []auditlog.Event{x.by(x.member, action, auditlog.ResultFailed, messages.ErrorClusterWriteOutcomeUnknown)}
	}
	wantEvents(t, call(pluginRoot+"/items"), unknown("acme_fake.x"))
	<-ran
	wantEvents(t, call(pluginRoot+"/hook"), nil) // of a public route only successes are recorded
	<-ran
	x.dyn.refuse = func(*DynamicRoute) error {
		leave()
		return messages.NewProductError(messages.ErrorPluginBusy, "busy", nil)
	}
	wantEvents(t, call(pluginRoot+"/items"), nil)

	sent := func(r *http.Request) { rpccontext.Sending(r.Context(), rpccontext.CallSend); leave() }
	for _, c := range []struct {
		name, path string
		h          http.HandlerFunc
		want       []auditlog.Event
	}{
		{"an error", "/things", func(w http.ResponseWriter, r *http.Request) { sent(r); writeErr(w, 500, r.Context().Err()) }, unknown("fake.create")},
		{"no word", "/things", func(_ http.ResponseWriter, r *http.Request) { sent(r) }, unknown("fake.create")},
		{"nothing sent", "/things", func(http.ResponseWriter, *http.Request) { leave() }, nil},
		{"nothing changed", "/things", func(_ http.ResponseWriter, r *http.Request) { sent(r); MarkAuditUnchanged(r.Context()) }, nil},
		{"its own event", "/things", func(_ http.ResponseWriter, r *http.Request) {
			sent(r)
			_ = x.st.AppendAudit(r.Context(), (&apiHandlers{}).audit(r), store.AuditObject{}, store.AuditResultOK, "")
		}, []auditlog.Event{x.by(x.member, "fake.create", auditlog.ResultOK, "")}},
		{"exempt", "/chunk", func(_ http.ResponseWriter, r *http.Request) { sent(r) }, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			x.compiled = c.h
			wantEvents(t, call(compiledRoot+c.path), c.want)
		})
	}
	before := len(x.memory.Events())
	if n := len(recorded(t, x.st, x.memory)); n != before {
		t.Errorf("%d events came later", n-before)
	}
}

// onceBroken panics at its first append.
type onceBroken struct {
	*auditlogtest.Memory
	broke atomic.Bool
}

func (s *onceBroken) Append(ctx context.Context, events []auditlog.Event) error {
	if s.broke.CompareAndSwap(false, true) {
		panic("no connection")
	}
	return s.Memory.Append(ctx, events)
}

// A storage that panics costs the event of a success. It neither breaks the
// answer nor makes a failure of it.
func TestAPanickingStorageDoesNotTurnASuccessIntoAFailure(t *testing.T) {
	storage := &onceBroken{Memory: &auditlogtest.Memory{}}
	st, err := store.OpenWith(memdb.DSN(t, ""), bus.New(), store.OpenOptions{Audit: true, AuditStorage: storage})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	answer := statusOnly(http.StatusCreated)
	rig := newTokenRigOn(t, st, func(d *Deps) {
		d.Extensions.Extensions = []Extension{scriptedExtension{[]RouteSpec{{Method: "POST", Pattern: "/x/fake/things", Community: true}}, &answer}}
	})
	if rec := rig.do(rig.session, "POST", compiledRoot+"/things", ""); rec.Code != http.StatusCreated {
		t.Errorf("answered %d %s", rec.Code, rec.Body)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if got := storage.Events(); !storage.broke.Load() || len(got) != 0 {
		t.Errorf("events = %+v, want none", got)
	}
	if c, _ := st.AuditCounters(); c.Dropped[store.AuditDropFailed] != 1 {
		t.Errorf("dropped %v, want one append_failed", c.Dropped)
	}
}

// What follows the answer runs once, also when it panics itself.
func TestWatchAnswerDoesNotTakeItsOwnPanicForTheHandlers(t *testing.T) {
	var calls []any
	func() {
		defer func() {
			if p := recover(); p != "after" {
				t.Errorf("the panic went on as %v", p)
			}
		}()
		watchAnswer(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil), statusOnly(200), func(_ *statusWriter, panicked any) {
			calls = append(calls, panicked)
			panic("after")
		})
	}()
	if len(calls) != 1 || calls[0] != nil {
		t.Errorf("called with %v, want once with nil", calls)
	}
}

// The event has the code of the answer also where a handler writes the answer
// itself.
func TestTheEventHasTheCodeOfTheAnswer(t *testing.T) {
	t.Run("an invitation without the live members", func(t *testing.T) {
		away := func(d *ClusterEnrollmentDeps) {
			d.LiveMembers = func(context.Context) ([]store.ClusterLiveMember, error) { return nil, errors.New("no leader") }
		}
		st, memory := auditedStore(t)
		rig := newMembershipRigOn(t, st, &fakeMembership{}, away)
		rec := rig.do(t, http.MethodPost, "/api/v1/cluster/invitations", rig.session, `{"replaces_key_fingerprint":"`+memberKey("a")+`"}`)
		if rec.Code != http.StatusServiceUnavailable || answerCode(t, rec) != ErrorClusterUnavailable || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("invite = %d %s", rec.Code, rec.Body)
		}
		if got := recorded(t, st, memory); len(got) != 1 || got[0].Result != auditlog.ResultFailed || got[0].Code != ErrorClusterUnavailable {
			t.Errorf("events = %+v", got)
		}
	})
	t.Run("a cluster that refuses the manifest", func(t *testing.T) {
		st, memory := auditedStore(t)
		rig := newKubeSourceRigOn(t, st)
		created := decodeKube[map[string]any](t, rig.do(rig.session, http.MethodPost, "/api/v1/kube/clusters",
			fmt.Sprintf(`{"name":"ack","server_url":"https://gw.example","provider_id":%d,"provider_cluster_id":"c-gpu","provider_pool_ids":["np-1"]}`, rig.provider)))
		rig.api.refuse = "clusterroles"
		rec := rig.do(rig.session, http.MethodPost, "/api/v1/kube/clusters/"+created["uuid"].(string)+"/apply", `{"dry_run":false}`)
		if rec.Code != http.StatusFailedDependency || answerCode(t, rec) != ErrorKubeClusterOperationFailed {
			t.Fatalf("apply = %d %s", rec.Code, rec.Body)
		}
		_ = st.Close()
		if got := memory.Events(); len(got) != 1 || got[0].Result != auditlog.ResultRefused || got[0].Code != ErrorKubeClusterOperationFailed {
			t.Errorf("events = %+v", got)
		}
	})
}
