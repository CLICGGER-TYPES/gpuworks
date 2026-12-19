package proxy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/healthcheck"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
	fakehandler "gpuworks.ai/gpuworks/test/fake-engine/handler"
)

// A probe takes a client request's path to a replica and back, but leaves
// no trace in the deployment's figures: no counters, no request record, no
// last request time. A client request through the same proxy does.
func TestAProbeIsAnsweredButNotAccounted(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, r.URL.Path+" "+string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"1"}}],"usage":{"prompt_tokens":9,"completion_tokens":1}}`)
	})
	p, acct, apiKey, depID, closeUpstream := newAccountingProxy(t, upstream)
	defer closeUpstream()
	var records []uxrecord.Request
	p.SetRequestSink(func(r uxrecord.Request) { records = append(records, r) })

	reply := p.Probe(context.Background(), depID, chatPath, map[string]any{"messages": []map[string]any{{"role": "user", "content": "1"}}, "max_tokens": 1})
	if reply.NoReplica || reply.HTTPStatus != http.StatusOK || reply.InstanceUUID != "omni-instance" || reply.Message != "" {
		t.Fatalf("reply = %+v", reply)
	}
	if len(bodies) != 1 || bodies[0] != chatPath+` {"max_tokens":1,"messages":[{"content":"1","role":"user"}],"model":"omni"}` {
		t.Fatalf("the replica received %q", bodies)
	}
	if _, ok := acct.LastRequestAt(depID); ok {
		t.Error("a probe set the deployment's last request time")
	}
	if _, samples := acct.snapshotAndClearDirty(); len(samples) != 0 {
		t.Errorf("a probe was accounted: %+v", samples)
	}
	if len(records) != 0 {
		t.Errorf("a probe left a request record: %+v", records)
	}
	if live := p.LiveRequests(depID, 10); len(live.Requests) != 0 {
		t.Errorf("a probe is still in flight: %+v", live)
	}

	// The same proxy accounts a client's request.
	req := httptest.NewRequest(http.MethodPost, chatPath, strings.NewReader(`{"model":"omni"}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	p.Handler()(httptest.NewRecorder(), req)
	if _, ok := acct.LastRequestAt(depID); !ok {
		t.Error("a client request did not set the last request time")
	}
	if _, samples := acct.snapshotAndClearDirty(); len(samples) == 0 {
		t.Error("a client request was not accounted")
	}
	if len(records) != 1 {
		t.Errorf("records = %d", len(records))
	}
}

type rerankProbe struct {
	gateway *Proxy
	target  healthcheck.Target
}

func (p rerankProbe) Targets(context.Context) ([]healthcheck.Target, error) {
	return []healthcheck.Target{p.target}, nil
}

func (p rerankProbe) Probe(ctx context.Context, id uint, path string, body map[string]any) healthcheck.Reply {
	r := p.gateway.Probe(ctx, id, path, body)
	return healthcheck.Reply{NoReplica: r.NoReplica, DataLaneUnavailable: r.DataLaneUnavailable, HTTPStatus: r.HTTPStatus, InstanceUUID: r.InstanceUUID, Message: r.Message}
}

func (p rerankProbe) Ready(id uint) (ready, known bool) { return p.gateway.ServesNow(id) }

func TestRerankProbeReachesTheDeclaredEndpoint(t *testing.T) {
	for _, tc := range []struct{ engine, path string }{
		{"sglang", "/v1/rerank"},
		{"vllm", "/v1/rerank"},
		{"vllm", "/rerank"},
	} {
		t.Run(tc.engine+tc.path, func(t *testing.T) {
			engine := fakehandler.New(fakehandler.Options{Model: "omni", Dialect: tc.engine})
			upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || r.URL.Path != tc.path || string(body) != `{"documents":["1"],"model":"omni","query":"1"}` {
					t.Errorf("engine received %s %s, read error %v", r.URL.Path, body, err)
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
				engine.ServeHTTP(w, r)
			})
			p, acct, _, id, closeUpstream := newAccountingProxyFor(t, upstream, &store.Deployment{Engine: tc.engine})
			defer closeUpstream()
			probe := rerankProbe{gateway: p, target: healthcheck.Target{
				DeploymentID: id, Kind: healthcheck.KindRerank, Path: tc.path, Active: true, Threshold: time.Minute,
			}}
			checker := healthcheck.New(probe, probe, nil)
			checker.Start(t.Context())
			checker.Wait()
			last, ok := checker.Health(id).Last()
			if !ok || last.Status != healthcheck.StatusOK || last.HTTPStatus != http.StatusOK || last.InstanceUUID != "omni-instance" {
				t.Fatalf("rerank probe = %+v", last)
			}
			if _, samples := acct.snapshotAndClearDirty(); len(samples) != 0 {
				t.Errorf("rerank probe was accounted: %+v", samples)
			}
		})
	}
}

func TestAProbeReportsAnErrorReplyATimeoutAndNoReplica(t *testing.T) {
	slow := make(chan struct{})
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "slow") {
			select {
			case <-slow:
			case <-r.Context().Done():
			}
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"message":"`+strings.Repeat("engine unavailable. ", 30)+`"}}`)
	})
	p, acct, _, depID, closeUpstream := newAccountingProxy(t, upstream)
	defer closeUpstream()
	defer close(slow)

	reply := p.Probe(context.Background(), depID, chatPath, map[string]any{"input": "1"})
	if reply.HTTPStatus != http.StatusInternalServerError || reply.InstanceUUID != "omni-instance" || !strings.HasPrefix(reply.Message, `{"error":{"message":"engine unavailable.`) || len(reply.Message) > probeMessageMax+len("…") {
		t.Fatalf("error reply = %+v", reply)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	reply = p.Probe(ctx, depID, chatPath, map[string]any{"input": "slow"})
	if reply.Message != context.DeadlineExceeded.Error() || reply.NoReplica {
		t.Fatalf("timed out = %+v", reply)
	}
	if _, samples := acct.snapshotAndClearDirty(); len(samples) != 0 {
		t.Errorf("failed probes were accounted: %+v", samples)
	}

	// Asleep: nothing to send to.
	if err := storeOf(p.store).UpdateInstanceStatus(proto.InstanceStatus{UUID: "omni-instance", State: proto.InstRunning, SleepLevel: 1, Phase: proto.PhaseSleep}); err != nil {
		t.Fatal(err)
	}
	if reply := p.Probe(context.Background(), depID, chatPath, map[string]any{"input": "1"}); !reply.NoReplica || reply.HTTPStatus != 0 {
		t.Fatalf("asleep = %+v", reply)
	}
	if reply := p.Probe(context.Background(), depID+100, chatPath, map[string]any{"input": "1"}); !reply.NoReplica {
		t.Fatalf("unknown deployment = %+v", reply)
	}
}

// GWKS-1108: when a new leader probes a deployment whose replica's node has no
// live agent session on this member yet, Proxy.Probe flags DataLaneUnavailable,
// the health checker records no failure and awaits the replica, and once the
// node registers the recovery pass immediately rechecks and records ok.
func TestProbeDataLaneUnavailableAwaitsSessionAndRecovers(t *testing.T) {
	hub := &reconnectingHub{
		budget:       15 * time.Millisecond,
		online:       map[string]bool{},
		reconnecting: map[string]bool{"node-a": true},
		registered:   make(chan struct{}),
	}
	p, _, dep := reconnectFixtureStore(t, hub, "node-a")
	p.routes.rebuild()

	reply := p.Probe(t.Context(), dep.ID, chatPath, healthcheck.Payload(healthcheck.KindChat))
	if !reply.DataLaneUnavailable || reply.HTTPStatus != http.StatusServiceUnavailable || reply.NoReplica {
		t.Fatalf("probe without live session = %+v; want DataLaneUnavailable 503", reply)
	}

	probe := rerankProbe{gateway: p, target: healthcheck.Target{
		DeploymentID: dep.ID, Kind: healthcheck.KindChat, Path: chatPath, Active: true, Threshold: time.Minute,
	}}
	checker := healthcheck.New(probe, probe, probe)
	checker.Start(t.Context())
	checker.Wait()

	h := checker.Health(dep.ID)
	if h.Status != healthcheck.StatusNoReplica || !h.AwaitingReplica || len(h.Recent) != 0 {
		t.Fatalf("initial health without session = %+v; want no_replica awaiting with empty Recent", h)
	}

	// Agent registers on the new leader: Recover immediately rechecks and gets ok.
	hub.register("node-a")
	checker.Recover(t.Context())
	checker.Wait()

	h = checker.Health(dep.ID)
	if h.Status != healthcheck.StatusOK || h.AwaitingReplica || len(h.Recent) != 1 || h.Recent[0].Status != healthcheck.StatusOK {
		t.Fatalf("health after agent registered = %+v; want ok with 1 probe and no prior failure", h)
	}
}
