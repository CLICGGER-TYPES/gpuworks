//go:build multiproc

package l2

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/integrationtest/fleet"
)

// TestFleetBenchmarkQueueDrainAcrossProcesses queues agent-origin evaluations
// across a fleet and lets the queue drain as runs end (ADR 0124,
// verification), with the server as its own process and the fleet of real
// agents as a second one.
//
// Every node gets several runs from the same load origin, so the first is
// admitted at creation and the rest queue behind it; each run's end admits the
// next on its node. The admission loop reads only the open runs, so its cost
// must not grow with the finished history: the server CPU spent over the last
// fifth of the drain, with four fifths already on record, stays within a
// factor of the second fifth's, when the most runs were open, both counted
// beyond the fleet's idle rate. The case also
// bounds the CPU per create and per run, and checks every run finished, each
// with an admission and an observed wait.
//
// Default shape: 200 nodes, 5 runs each (1000 runs), one short request per run
// against a fake endpoint in this process:
//
//	GPUWORKS_TEST_PERF=1 go test -count=1 -v -tags=multiproc -timeout 60m ./test/l2/ -run '^TestFleetBenchmarkQueueDrainAcrossProcesses$'
//
// Knobs: GPUWORKS_FLEET_NODES (200), GPUWORKS_BENCH_QUEUE_PER_NODE (5);
// budgets GPUWORKS_BENCH_QUEUE_MAX_CPU_MS_PER_CREATE (100),
// GPUWORKS_BENCH_QUEUE_MAX_CPU_MS_PER_RUN (60, per finished run over the whole
// drain) and GPUWORKS_BENCH_QUEUE_MAX_GROWTH (2: last fifth against second, as
// a factor).
func TestFleetBenchmarkQueueDrainAcrossProcesses(t *testing.T) {
	if os.Getenv("GPUWORKS_TEST_PERF") != "1" {
		t.Skip("benchmark queue drain case; set GPUWORKS_TEST_PERF=1 on an idle host to run (full command in the test's doc comment)")
	}
	nodeCount := max(fleet.EnvInt("GPUWORKS_FLEET_NODES", 200), 1)
	perNode := max(fleet.EnvInt("GPUWORKS_BENCH_QUEUE_PER_NODE", 5), 2)
	maxCPUPerRun := time.Duration(fleet.EnvInt("GPUWORKS_BENCH_QUEUE_MAX_CPU_MS_PER_RUN", 60)) * time.Millisecond
	maxGrowth := float64(fleet.EnvInt("GPUWORKS_BENCH_QUEUE_MAX_GROWTH", 2))
	maxCPUPerCreate := time.Duration(fleet.EnvInt("GPUWORKS_BENCH_QUEUE_MAX_CPU_MS_PER_CREATE", 100)) * time.Millisecond
	total := nodeCount * perNode
	requireFleetFileDescriptors(t, 6*nodeCount+2048)

	// The endpoint every run measures: a model list and one short streamed
	// answer with usage, as an OpenAI-compatible engine sends it. Answers
	// wait for the gate, so no run ends before every run is created.
	gate := make(chan struct{})
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"queue-model","object":"model"}]}`))
		case "/v1/chat/completions":
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n" +
				"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(endpoint.Close)
	opened := false
	open := func() {
		if !opened {
			opened = true
			close(gate)
		}
	}
	t.Cleanup(open)

	serverBin := fleetBinary(t, "GPUWORKS_FLEET_SERVER_BIN", "./cmd/gpuworks")
	hostBin := fleetBinary(t, "GPUWORKS_FLEET_HOST_BIN", "./test/l2/cmd/fleet-host")
	workRoot := fleetWorkRoot(t)
	dataDir := workRoot + "/server-data"
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	port := freePort(t)
	base := "http://127.0.0.1:" + port
	server := serverCommand(t, fleetAdminPassword, serverBin, "serve", "--addr", "127.0.0.1:"+port, "--data", dataDir)
	server.Stdout, server.Stderr = fleetProcessLog(t, workRoot, "server.log")
	if err := server.Start(); err != nil {
		t.Fatalf("start the control plane: %v", err)
	}
	t.Cleanup(func() { stopProcess(server) })
	client := fleetLogin(t, base)

	roster := make([]fleetRosterEntry, 0, nodeCount)
	for i := 0; i < nodeCount; i++ {
		name := fmt.Sprintf("queue-node-%04d", i)
		identity, err := client.CreateNode(name)
		if err != nil {
			t.Fatalf("enrol %s: %v", name, err)
		}
		roster = append(roster, fleetRosterEntry{Name: name, UUID: identity.UUID, Token: identity.Token})
	}
	rosterPath := workRoot + "/roster.json"
	writeFleetRoster(t, rosterPath, roster)
	readyPath := workRoot + "/fleet.ready"
	host := exec.Command(hostBin,
		"--roster", rosterPath, "--server", base,
		"--state-root", workRoot+"/agents",
		"--model-dir", workRoot+"/preloaded-model", "--ready", readyPath,
		"--log", workRoot+"/fleet-agent.log")
	host.Env = os.Environ()
	host.Stdout, host.Stderr = fleetProcessLog(t, workRoot, "fleet-host.log")
	if err := host.Start(); err != nil {
		t.Fatalf("start the fleet: %v", err)
	}
	t.Cleanup(func() { stopProcess(host) })
	waitForFile(t, readyPath, time.Minute)
	if _, err := fleet.WaitFleetCards(client, nodeCount, 1, 10*time.Minute); err != nil {
		t.Fatal(err)
	}

	// Round-robin over the nodes, so the ids interleave and every node's
	// first run is admitted at creation while the others queue behind it.
	created := time.Now()
	createCPU := readProcessCPU(server.Process.Pid)
	queuedAtCreate := 0
	for round := 0; round < perNode; round++ {
		for _, node := range roster {
			body, _ := json.Marshal(map[string]any{
				"name": fmt.Sprintf("queue-%s-%d", node.Name, round), "target_kind": "external",
				"base_url": endpoint.URL, "model": "queue-model", "load_origin": node.UUID,
				"conflict_policy": "queue", "mode": "grid",
				"dataset": map[string]any{"kind": "imported", "samples": []any{map[string]any{
					"messages": []any{map[string]string{"role": "user", "content": "queue drain"}}, "output_tokens": 2,
				}}},
				"search": map[string]any{"concurrency": []int{1}, "requests_per_point_multiplier": 1, "warmup_requests": 0},
			})
			var run struct {
				ID    uint   `json:"id"`
				State string `json:"state"`
			}
			if err := client.PostJSON("/api/v1/benchmarks", body, &run); err != nil {
				t.Fatalf("create run %d on %s: %v", round, node.Name, err)
			}
			if want := map[bool]string{true: "pending", false: "queued"}[round == 0]; run.State != want {
				t.Fatalf("run %d on %s is %q at creation, want %q", round, node.Name, run.State, want)
			}
			if run.State == "queued" {
				queuedAtCreate++
			}
		}
	}
	createCPU = readProcessCPU(server.Process.Pid) - createCPU
	t.Logf("created %d runs (%d queued) in %s, server %.1f CPU-s (%.1f ms per create)", total, queuedAtCreate, time.Since(created).Round(time.Millisecond), createCPU, createCPU*1000/float64(total))
	// Each create decides in its transaction over every run not yet
	// finished, up to all of them here, and probes the endpoint from the node.
	if perCreate := time.Duration(createCPU * float64(time.Second) / float64(total)); perCreate > maxCPUPerCreate {
		t.Errorf("creating cost the server %s of CPU per run (budget %s)", perCreate, maxCPUPerCreate)
	}

	// Drain. The dashboard counts are one count query each, so watching them
	// costs the server little next to what it measures.
	type summary struct {
		Tasks struct {
			Benchmarks       int `json:"benchmarks"`
			BenchmarksQueued int `json:"benchmarks_queued"`
		} `json:"tasks"`
	}
	// CPU at the end of each fifth of the drain. The first fifth is mostly
	// the runs admitted at creation, ending at once when the gate opens, so
	// the comparison is the second fifth (the most runs open, little
	// history) against the last (the least open, the most history).
	// The fleet costs the server CPU while nothing changes (heartbeats,
	// telemetry); that idle rate, measured while every run waits at the
	// gate, is taken out of each fifth by its length, so the fifths compare
	// the work the drain itself did.
	idleFrom, idleCPU := time.Now(), readProcessCPU(server.Process.Pid)
	time.Sleep(10 * time.Second)
	idleRate := (readProcessCPU(server.Process.Pid) - idleCPU) / time.Since(idleFrom).Seconds()
	t.Logf("idle fleet: %.3f CPU-s per second", idleRate)
	fifth := max(total/5, 1)
	started := time.Now()
	drainBefore := readProcessCPU(server.Process.Pid)
	open()
	type mark struct {
		cpu float64
		at  time.Duration
	}
	marks := make([]mark, 0, 5)
	deadline := started.Add(30 * time.Minute)
	for {
		var now summary
		if err := client.GetJSON("/api/v1/dashboard/summary", &now); err != nil {
			t.Fatalf("read the dashboard: %v", err)
		}
		ended := total - now.Tasks.Benchmarks - now.Tasks.BenchmarksQueued
		cpu := readProcessCPU(server.Process.Pid) - drainBefore
		for len(marks) < 4 && ended >= (len(marks)+1)*fifth {
			marks = append(marks, mark{cpu, time.Since(started)})
			t.Logf("fifth %d: %d ended in %s, %.2f CPU-s so far", len(marks), ended, time.Since(started).Round(time.Second), cpu)
		}
		if ended >= total {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after %s, %d runs still admitted and %d queued", time.Since(started).Round(time.Second), now.Tasks.Benchmarks, now.Tasks.BenchmarksQueued)
		}
		time.Sleep(time.Second)
	}
	drainCPU, drained := readProcessCPU(server.Process.Pid)-drainBefore, time.Since(started)
	for len(marks) < 4 {
		marks = append(marks, mark{drainCPU, drained})
	}
	work := func(from, to mark) float64 { return max(to.cpu-from.cpu-idleRate*(to.at-from.at).Seconds(), 0) }
	secondFifthCPU, lastFifthCPU := work(marks[0], marks[1]), work(marks[3], mark{drainCPU, drained})
	t.Logf("drained %d runs in %s: server %.1f CPU-s (%.1f ms per run); beyond the idle rate, second fifth %.2f CPU-s, last fifth %.2f CPU-s",
		total, drained.Round(time.Second), drainCPU, drainCPU*1000/float64(total), secondFifthCPU, lastFifthCPU)

	type listedRun struct {
		Name        string          `json:"name"`
		State       string          `json:"state"`
		Error       string          `json:"error"`
		AdmittedAt  *time.Time      `json:"admitted_at"`
		QueueWaitMS json.RawMessage `json:"queue_wait_ms"`
		Queue       json.RawMessage `json:"queue"`
	}
	// The list answers one page at a time: read every page.
	var listed []listedRun
	for page := 1; len(listed) < total; page++ {
		var list struct {
			Items []listedRun `json:"items"`
			Total int         `json:"total"`
		}
		if err := client.GetJSON(fmt.Sprintf("/api/v1/benchmarks?page=%d&page_size=200", page), &list); err != nil {
			t.Fatal(err)
		}
		if list.Total != total || len(list.Items) == 0 {
			t.Fatalf("page %d lists %d of %d runs, want a total of %d", page, len(list.Items), list.Total, total)
		}
		listed = append(listed, list.Items...)
	}
	if len(listed) != total {
		t.Fatalf("%d runs listed, want %d", len(listed), total)
	}
	waited := 0
	for _, run := range listed {
		if run.State != "done" {
			t.Errorf("%s ended %s (%s), want done", run.Name, run.State, run.Error)
			continue
		}
		wait, err := strconv.ParseInt(string(run.QueueWaitMS), 10, 64)
		if run.AdmittedAt == nil || err != nil || wait < 0 || len(run.Queue) != 0 {
			t.Errorf("%s: admitted_at %v, queue_wait_ms %s, queue %s; want an admission, an observed wait and no queue", run.Name, run.AdmittedAt, run.QueueWaitMS, run.Queue)
		}
		if wait > 0 {
			waited++
		}
	}
	if waited < queuedAtCreate {
		t.Errorf("%d runs observed a wait; %d queued at creation", waited, queuedAtCreate)
	}
	if perRun := time.Duration(drainCPU * float64(time.Second) / float64(total)); perRun > maxCPUPerRun {
		t.Errorf("the drain cost the server %s of CPU per run (budget %s)", perRun, maxCPUPerRun)
	}
	if lastFifthCPU > maxGrowth*secondFifthCPU+1 {
		t.Errorf("the last fifth of the drain cost %.2f CPU-s against %.2f for the second: admission grows with the finished history (budget %.0fx)", lastFifthCPU, secondFifthCPU, maxGrowth)
	}
}
