package benchmark

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/testenv"
	fakehandler "gpuworks.ai/gpuworks/test/fake-engine/handler"
)

// A run's terminal status that was in flight when its session ended never
// reaches the server: the agent's send succeeded, so it does not queue it
// again, and the server still holds the run as running and lists it in the
// replay to the agent's next session. The agent that ran it to its end does
// not execute it again (no second round of load on the target): it resends
// the terminal status, which the server applies once (ADR 0110 decision 9).
//
// The link holds what the agent sent for a one-way delay; dropping it
// discards that, as a yamux stream reset by the session's end discards its
// buffer. Two more replays reach the agent before its resend is applied, so
// it resends three times; the store's terminal guard applies the first.
func TestReplayedEndedRunIsNotExecutedAgainAndItsEndIsAppliedOnce(t *testing.T) {
	const requests = 2
	var started, finished atomic.Int32
	engine := fakehandler.New(fakehandler.Options{Model: "fake-model", PromptTokens: 4, CompletionTokens: 2, ResponseText: "xy"})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		completion := r.URL.Path == "/v1/chat/completions" || r.URL.Path == "/v1/completions"
		if completion {
			started.Add(1)
		}
		engine.ServeHTTP(w, r)
		if completion {
			finished.Add(1)
		}
	}))
	defer target.Close()
	const oneWay = 1500 * time.Millisecond
	env := testenv.New(t)
	link := env.NewShapedLink(t, testenv.ShapedLinkConfig{RTT: 2 * oneWay})
	node := env.AddNode("benchmark-replay-node", testenv.WithGPUs(1, testenv.GPUSpec{Model: "A100"}), testenv.WithDriverName("docker"), testenv.WithShapedLink(link), testenv.WithDataLaneDisabled())
	env.WaitNodeOnline(t, "benchmark-replay-node")
	body, _ := json.Marshal(map[string]any{"name": "agent replay", "target_kind": "external", "base_url": target.URL, "model": "fake-model", "load_origin": node.UUID, "tokenizer_ref": benchmarkTestTokenizer(t), "dataset": map[string]any{"kind": "random", "input_tokens": 4, "output_tokens": 2}, "mode": "grid", "search": map[string]any{"concurrency": []int{1}, "isl": []int{4}, "osl": []int{2}, "requests_per_point_multiplier": requests}})
	resp, err := env.API(t).PostJSON("/api/v1/benchmarks", body)
	if err != nil {
		t.Fatal(err)
	}
	var created struct {
		ID uint `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	resp.Body.Close()
	if created.ID == 0 {
		t.Fatalf("create status=%d", resp.StatusCode)
	}

	// The run ends on the agent; its point and terminal status are on the link.
	env.Eventually(t, 30*time.Second, func() bool { return finished.Load() >= requests })
	time.Sleep(oneWay / 5)
	if run, _ := env.Store().GetBenchmarkRun(created.ID); run == nil || run.State == "done" {
		t.Fatalf("the terminal status arrived before the link was cut: %+v", run)
	}
	link.Drop()

	// The agent reconnects; its new session replays the run. Two more
	// replays follow before the resend can arrive.
	before := env.Store().Bus.Generation("benchmark")
	replays := 0
	env.Eventually(t, 30*time.Second, func() bool {
		if env.Hub().SyncNode(node.UUID) == nil {
			replays++
		}
		return replays == 2
	})
	env.Eventually(t, 30*time.Second, func() bool {
		run, _ := env.Store().GetBenchmarkRun(created.ID)
		return run != nil && run.State == "done"
	})
	// Long enough for the other resends and a rerun's first request to land.
	time.Sleep(2 * oneWay)

	if got := started.Load(); got != requests {
		t.Fatalf("the replay executed the run again: %d completions requested, the run sends %d", got, requests)
	}
	run, _ := env.Store().GetBenchmarkRun(created.ID)
	if run.EndedAt == nil || run.Verdict == "" {
		t.Fatalf("the resent end was not applied: ended_at=%v verdict=%q", run.EndedAt, run.Verdict)
	}
	if got := env.Store().Bus.Generation("benchmark") - before; got != 1 {
		t.Fatalf("the run changed %d times after the reconnect, want its end applied once", got)
	}
}
