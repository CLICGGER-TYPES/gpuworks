package credentialrotation

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/server/aihelper"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
	"gpuworks.ai/gpuworks/internal/testenv/apiwire"
	"gpuworks.ai/gpuworks/internal/testenv/extsign"
	fakehandler "gpuworks.ai/gpuworks/test/fake-engine/handler"
)

// login signs the administrator in and returns a console client.
func (w *world) login(t testing.TB) *testenv.APIClient {
	t.Helper()
	var out struct {
		Token string `json:"token"`
	}
	decode(t, callT(t, w.as(""), http.MethodPost, "/api/v1/auth/login", map[string]string{"username": "admin", "password": testenv.AdminPassword}, http.StatusOK), &out)
	if out.Token == "" {
		t.Fatal("login gave no token")
	}
	return w.as(out.Token)
}

// M1: a session signed in before the rotation is still a session after it,
// and signing in works on both sides.
func (w *world) rowSessions() row {
	var before *testenv.APIClient
	me := func(t *testing.T, client *testenv.APIClient) {
		raw := callT(t, client, http.MethodGet, "/api/v1/auth/me", nil, http.StatusOK)
		if !bytes.Contains(raw, []byte(`"admin"`)) {
			t.Fatalf("/auth/me = %s", raw)
		}
	}
	return row{cell: "M1",
		before: func(t *testing.T) { before = w.login(t); me(t, before) },
		after: func(t *testing.T, _ rotation) {
			me(t, before)
			me(t, w.admin)
			me(t, w.login(t))
		},
	}
}

// M2: singleton settings are written and read back, before and after.
func (w *world) rowSettings() row {
	write := func(t *testing.T, seconds int) {
		w.call(t, w.admin, http.MethodPut, "/api/v1/settings/deployment", map[string]int{"start_timeout_sec": seconds}, http.StatusOK)
		if got := w.env.Store().DeploymentPolicy().StartTimeoutSec; got != seconds {
			t.Fatalf("start timeout after the write = %d, want %d", got, seconds)
		}
		w.call(t, w.admin, http.MethodGet, "/api/v1/settings", nil, http.StatusOK)
	}
	return row{cell: "M2",
		before: func(t *testing.T) { write(t, 900) },
		after:  func(t *testing.T, _ rotation) { write(t, 960) },
	}
}

// M11: the outbound policy, written into this server's server.yaml, is
// written and read back with its revision, before and after.
func (w *world) rowOutboundPolicy() row {
	type policy struct {
		Restrict bool     `json:"restrict_private_hosts"`
		Allow    []string `json:"allow_private_hosts"`
		Editable bool     `json:"editable"`
		Revision string   `json:"revision"`
	}
	read := func(t *testing.T) policy {
		var p policy
		decode(t, w.call(t, w.admin, http.MethodGet, "/api/v1/server/outbound-policy", nil, http.StatusOK), &p)
		return p
	}
	write := func(t *testing.T, allow []string) {
		now := read(t)
		if !now.Editable || now.Revision == "" {
			t.Fatalf("outbound policy = %+v", now)
		}
		w.call(t, w.admin, http.MethodPut, "/api/v1/server/outbound-policy", map[string]any{"restrict_private_hosts": true, "allow_private_hosts": allow, "revision": now.Revision}, http.StatusOK)
		got := read(t)
		if !got.Restrict || strings.Join(got.Allow, ",") != strings.Join(allow, ",") || got.Revision == now.Revision {
			t.Fatalf("outbound policy after the write = %+v", got)
		}
	}
	return row{cell: "M11",
		before: func(t *testing.T) { write(t, []string{"127.0.0.1", "192.0.2.50"}) },
		after:  func(t *testing.T, _ rotation) { write(t, []string{"127.0.0.1"}) },
	}
}

// M3: catalog entries are created and listed, before and after.
func (w *world) rowCatalog() row {
	create := func(t *testing.T, name string, value int) {
		w.call(t, w.admin, http.MethodPost, "/api/v1/priority-classes", map[string]any{"name": name, "value": value}, http.StatusCreated)
		raw := w.call(t, w.admin, http.MethodGet, "/api/v1/priority-classes", nil, http.StatusOK)
		if !bytes.Contains(raw, []byte(`"`+name+`"`)) {
			t.Fatalf("priority classes do not list %s: %s", name, raw)
		}
		if raw := w.call(t, w.admin, http.MethodGet, "/api/v1/models", nil, http.StatusOK); !bytes.Contains(raw, []byte(`"qwen3-4b-fake"`)) {
			t.Fatalf("models list = %s", raw)
		}
	}
	return row{cell: "M3",
		before: func(t *testing.T) { create(t, "gold-before", 31) },
		after: func(t *testing.T, _ rotation) {
			if raw := w.call(t, w.admin, http.MethodGet, "/api/v1/priority-classes", nil, http.StatusOK); !bytes.Contains(raw, []byte(`"gold-before"`)) {
				t.Fatalf("the class made before the rotation is gone: %s", raw)
			}
			create(t, "gold-after", 32)
		},
	}
}

// M5: a benchmark tokenizer is imported, before and after; the one imported
// before is still the one a run loads afterwards. The server sends the load:
// only a server reads a tokenizer it keeps (artifact://), and a node-origin
// run with one is refused at creation (BENCHMARK_TOKENIZER_NOT_ON_NODE).
// Imports are named by their content (ADR 0120 decision 2.1): the import
// after sends other bytes and gets another reference, and the bytes from
// before, sent again, still name the same one.
func (w *world) rowMaterial() row {
	const (
		beforeBytes = `{"model":{"vocab":{"a":0,"b":1,"c":2}}}`
		afterBytes  = `{"model":{"vocab":{"a":0,"b":1,"c":2,"d":3}}}`
	)
	importTokenizer := func(t *testing.T, body string) string {
		var out struct {
			Ref string `json:"tokenizer_ref"`
		}
		decode(t, w.call(t, w.admin, http.MethodPost, "/api/v1/benchmarks/tokenizers/import", body, http.StatusOK), &out)
		if out.Ref == "" {
			t.Fatal("tokenizer import gave no reference")
		}
		return out.Ref
	}
	engine := newHTTPServer(w.t, fakehandler.New(fakehandler.Options{Model: "material-model", ResponseText: "ab", PromptTokens: 4, CompletionTokens: 2}))
	var before string
	return row{cell: "M5",
		before: func(t *testing.T) { before = importTokenizer(t, beforeBytes) },
		after: func(t *testing.T, _ rotation) {
			if after := importTokenizer(t, afterBytes); after == before {
				t.Fatalf("tokenizer references %q before, %q after for other bytes", before, after)
			}
			if again := importTokenizer(t, beforeBytes); again != before {
				t.Fatalf("the bytes imported before named %q then, %q after the rotation", before, again)
			}
			var created struct {
				ID uint `json:"id"`
			}
			decode(t, w.call(t, w.admin, http.MethodPost, "/api/v1/benchmarks", map[string]any{
				"name": "material from before", "target_kind": "external", "base_url": engine.URL, "model": "material-model",
				"load_origin": "server", "tokenizer_source": "upload", "tokenizer_ref": before,
				"dataset": map[string]any{"kind": "random", "input_tokens": 4, "output_tokens": 2}, "mode": "grid",
				"search": map[string]any{"concurrency": []int{1}, "isl": []int{4}, "osl": []int{2}, "requests_per_point_multiplier": 2},
			}, http.StatusAccepted), &created)
			run := w.benchmarkDone(t, created.ID)
			if run.TokenizerRef != before {
				t.Fatalf("the run loaded %q, not the tokenizer imported before the rotation %q", run.TokenizerRef, before)
			}
		},
	}
}

// M9: the console's reads answer, and the dashboard counts no node
// offline, before and after.
func (w *world) rowConsoleReads() row {
	read := func(t *testing.T) {
		var summary dto.DashboardSummary
		decode(t, w.call(t, w.admin, http.MethodGet, "/api/v1/dashboard/summary", nil, http.StatusOK), &summary)
		// Other rows add nodes of their own: enrolled cluster members that
		// never connect stay connecting, and the server_dial node is online.
		// None is offline, and every node of this world is online, the
		// rotated one included.
		if summary.Nodes.Offline != 0 || summary.Nodes.Online < len(w.nodes) {
			t.Fatalf("dashboard nodes = %+v, %d of them this world's online nodes", summary.Nodes, len(w.nodes))
		}
		for name := range w.nodes {
			if row := w.nodeRow(t, name); row.State != store.NodeStateOnline || !w.env.Hub().Online(row.UUID) {
				t.Fatalf("node %s is %s, session online %v", name, row.State, w.env.Hub().Online(row.UUID))
			}
		}
		for _, path := range []string{"/api/v1/dashboard/attention", "/api/v1/notices", "/api/v1/console/manifest"} {
			if raw := w.call(t, w.admin, http.MethodGet, path, nil, http.StatusOK); !json.Valid(raw) {
				t.Fatalf("%s = %s", path, raw)
			}
		}
		for _, inst := range w.running(t, w.steadyChat, 1) {
			if raw := w.call(t, w.admin, http.MethodGet, "/api/v1/instances/"+inst.UUID+"/events", nil, http.StatusOK); !json.Valid(raw) {
				t.Fatalf("instance events = %s", raw)
			}
		}
	}
	return row{cell: "M9", before: read, after: func(t *testing.T, _ rotation) { read(t) }}
}

// M10: a debug session opened before the rotation is still open after it,
// a diagnostic bundle is built on both sides, and the one built afterwards
// reads the rotated node's part through its new session.
func (w *world) rowDiagnostics() row {
	bundle := func(t *testing.T, node string) map[string]string {
		// An installed agent logs to agent.log in its state directory; the
		// harness agent logs to the test, so the file is written here as
		// that logger would, for the collection to read.
		logPath := filepath.Join(w.node(node).StateDir(), "agent.log")
		line := fmt.Sprintf("level=INFO msg=\"collected %s\"\n", time.Now().Format(time.RFC3339Nano))
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(line)
		_ = f.Close()
		var started struct {
			ID string `json:"id"`
		}
		decode(t, w.call(t, w.admin, http.MethodPost, "/api/v1/diagnostics/bundles", map[string]any{"doctor": false, "node_uuids": []string{w.node(node).UUID}}, http.StatusAccepted), &started)
		var got struct {
			State string `json:"state"`
			Items []struct {
				Path   string `json:"path"`
				Status string `json:"status"`
				Code   string `json:"code"`
			} `json:"items"`
		}
		w.env.Eventually(t, 60*time.Second, func() bool {
			decode(t, w.call(t, w.admin, http.MethodGet, "/api/v1/diagnostics/bundles/"+started.ID, nil, http.StatusOK), &got)
			return got.State != "running"
		})
		if got.State != "ready" {
			t.Fatalf("bundle %s = %+v", started.ID, got)
		}
		parts := map[string]string{}
		for _, item := range got.Items {
			if strings.HasPrefix(item.Path, "nodes/"+w.node(node).UUID) {
				parts[item.Path] = item.Status + " " + item.Code
			}
		}
		for path, status := range parts {
			if strings.HasPrefix(status, "fail") || strings.HasPrefix(status, "skip") {
				t.Fatalf("bundle part %s of node %s = %s", path, node, status)
			}
		}
		if !strings.HasPrefix(parts["nodes/"+w.node(node).UUID+"/agent.log"], "pass") {
			t.Fatalf("bundle %s did not collect the agent log of node %s: %+v", started.ID, node, got.Items)
		}
		return parts
	}
	session := func(t *testing.T) map[string]any {
		var out struct {
			Session map[string]any `json:"session"`
		}
		decode(t, w.call(t, w.admin, http.MethodGet, "/api/v1/diagnostics/debug-session", nil, http.StatusOK), &out)
		return out.Session
	}
	return row{cell: "M10",
		before: func(t *testing.T) {
			w.call(t, w.admin, http.MethodPost, "/api/v1/diagnostics/debug-session", map[string]any{"duration_seconds": 3600, "max_bytes": 1 << 20,
				"node_uuids": []string{w.node(steadyNode).UUID, w.node(rotatedNode).UUID}}, http.StatusCreated)
			if s := session(t); s["open"] != true {
				t.Fatalf("debug session = %v", s)
			}
			bundle(t, steadyNode)
		},
		after: func(t *testing.T, _ rotation) {
			if s := session(t); s["open"] != true {
				t.Fatalf("debug session after the rotation = %v", s)
			}
			bundle(t, steadyNode)
			bundle(t, rotatedNode)
			w.call(t, w.admin, http.MethodDelete, "/api/v1/diagnostics/debug-session", nil, http.StatusOK)
		},
	}
}

// O1/O4: an engine's log lines on the rotated node are searchable, from
// the instance before the rotation and from one started after it, which
// the node can only have sent with its new token.
func (w *world) rowLogs() row {
	search := func(t *testing.T, instance string) {
		var page struct {
			Items []struct {
				Instance string `json:"instance"`
				Line     string `json:"line"`
			} `json:"items"`
		}
		var last []byte
		if !w.env.EventuallyNoFail(30*time.Second, func() bool {
			last = w.call(t, w.admin, http.MethodGet, "/api/v1/logs/search?"+url.Values{"instance": {instance}}.Encode(), nil, http.StatusOK)
			decode(t, last, &page)
			for _, item := range page.Items {
				if item.Instance != instance {
					t.Fatalf("log search for %s returned %+v", instance, item)
				}
				if item.Line == "INFO Application startup complete" {
					return true
				}
			}
			return false
		}) {
			t.Fatalf("the log lines of instance %s are not searchable: %s", instance, last)
		}
	}
	return row{cell: "O1",
		before: func(t *testing.T) {
			serving, err := w.env.Store().DeploymentsByServedName(store.DefaultTenantID, "c1-rotated")
			if err != nil || len(serving) == 0 {
				t.Fatalf("no active deployment serves c1-rotated: %v", err)
			}
			rotated := &serving[0]
			search(t, w.running(t, rotated.ID, 1)[0].UUID)
		},
		after: func(t *testing.T, _ rotation) {
			id := w.deploy(t, map[string]any{"node_uuid": w.node(rotatedNode).UUID, "served_name": "o1-logs"})
			search(t, w.running(t, id, 1)[0].UUID)
			w.deleteDeployment(t, id)
		},
	}
}

// O2/O4: the rotated node's card metrics are queryable, and a value it
// reports only after the rotation arrives.
func (w *world) rowMetrics() row {
	report := func(t *testing.T, value float64) {
		rotated := w.node(rotatedNode)
		var metrics []gpu.Metric
		for _, g := range rotated.Prober.GPUs {
			metrics = append(metrics, gpu.Metric{Index: g.Index, UUID: g.UUID, Vendor: "nvidia", Values: map[string]float64{"gpuworks_gpu_utilization": value}})
		}
		rotated.Prober.SetMetrics(metrics)
		q := url.Values{"metric": {"gpuworks_gpu_utilization"}, "range": {"1h"}, "step": {"1s"}, "node": {rotated.UUID}, "gpu": {"0"}}
		var series []apiwire.MetricSeries
		if !w.env.EventuallyNoFail(30*time.Second, func() bool {
			raw := w.call(t, w.admin, http.MethodGet, "/api/v1/metrics/query?"+q.Encode(), nil, http.StatusOK)
			if err := apiwire.ReadList(bytes.NewReader(raw), &series); err != nil {
				t.Fatalf("metrics query: %v: %s", err, raw)
			}
			return len(series) > 0 && len(series[0].Points) > 0 && series[0].Points[len(series[0].Points)-1].Value == value
		}) {
			t.Fatalf("the rotated node's utilization %v did not arrive: %+v", value, series)
		}
	}
	return row{cell: "O2",
		before: func(t *testing.T) { report(t, 41) },
		after:  func(t *testing.T, _ rotation) { report(t, 77) },
	}
}

// O3: requests served are counted in the usage analytics, the ones
// answered after the rotation on top of the ones before. Usage is written
// once a minute; the quality figures, every five, are the same counters.
func (w *world) rowUsage() row {
	var counted int64
	var id uint
	requests := func(t *testing.T) int64 {
		now := time.Now()
		var out dto.UsageAnalytics
		decode(t, w.call(t, w.admin, http.MethodGet, fmt.Sprintf("/api/v1/analytics/usage?from=%d&to=%d&deployment=%d", now.Add(-time.Hour).UnixMilli(), now.Add(time.Minute).UnixMilli(), id), nil, http.StatusOK), &out)
		return out.Totals.Requests
	}
	// The deployment is this row's own, so every request it counts is one
	// this row sent: exactly n more, once the minute's flush has landed.
	serve := func(t *testing.T, n int64) {
		for range n {
			w.chat(t, w.keptKey, "o3-usage")
		}
		want := counted + n
		if !w.env.EventuallyNoFail(150*time.Second, func() bool { return requests(t) >= want }) {
			t.Fatalf("usage counts %d requests, want %d", requests(t), want)
		}
		if got := requests(t); got != want {
			t.Fatalf("usage counts %d requests, want exactly %d", got, want)
		}
		counted = want
	}
	return row{cell: "O3",
		before: func(t *testing.T) {
			id = w.deploy(t, map[string]any{"node_uuid": w.node(rotatedNode).UUID, "served_name": "o3-usage"})
			w.running(t, id, 1)
			if counted = requests(t); counted != 0 {
				t.Fatalf("a new deployment already counts %d requests", counted)
			}
			serve(t, 2)
		},
		after: func(t *testing.T, _ rotation) { serve(t, 3) },
	}
}

// O5: the traces of gateway requests reach the OTLP collector, before and
// after, and the usage report preview answers.
func (w *world) rowExport() row {
	traced := func(t *testing.T, served string) {
		id := w.chat(t, w.keptKey, served)
		if !w.env.EventuallyNoFail(30*time.Second, func() bool { return w.collector.has(id) }) {
			t.Fatalf("request %s on %s did not reach the trace collector", id, served)
		}
		w.call(t, w.admin, http.MethodGet, "/api/v1/usage-report/preview", nil, http.StatusOK)
	}
	return row{cell: "O5",
		before: func(t *testing.T) {
			w.call(t, w.admin, http.MethodPut, "/api/v1/telemetry/export", map[string]any{"enabled": true, "endpoint": w.collectorURL, "sample_ratio": 1}, http.StatusOK)
			traced(t, "c1-rotated")
		},
		after: func(t *testing.T, _ rotation) { traced(t, "c1-rotated"); traced(t, "steady") },
	}
}

// I1: the assistant answers a question by reading the platform's API, with
// a node's details it reads through call_api, before and after.
func (w *world) rowAssistant() row {
	ask := func(t *testing.T, node string) {
		path := "/api/v1/nodes/" + w.node(node).UUID
		w.llm.ask(path)
		w.call(t, w.admin, http.MethodPost, "/api/v1/ai/ask", map[string]any{"task": aihelper.TaskAsk, "question": "how is node " + node}, http.StatusOK)
		replies := w.llm.toolReplies()
		if len(replies) != 1 || !strings.Contains(replies[0], w.node(node).UUID) {
			t.Fatalf("the assistant read %s as %v", path, replies)
		}
	}
	return row{cell: "I1",
		before: func(t *testing.T) {
			w.call(t, w.admin, http.MethodPost, "/api/v1/ai/configs", map[string]any{"name": "scripted", "base_url": w.llmURL, "api_key": "scripted-key", "model": "m", "is_default": true}, http.StatusOK, http.StatusCreated)
			ask(t, steadyNode)
		},
		after: func(t *testing.T, _ rotation) { ask(t, steadyNode); ask(t, rotatedNode) },
	}
}

// I2: an MCP client with a platform token minted before the rotation keeps
// calling tools after it, and one minted afterwards does too.
func (w *world) rowMCP() row {
	var before string
	mint := func(t *testing.T, name string) string {
		var out struct {
			Token string `json:"token"`
		}
		decode(t, w.call(t, w.admin, http.MethodPost, "/api/v1/platform-tokens", map[string]string{"name": name, "scope": "read"}, http.StatusCreated), &out)
		if out.Token == "" {
			t.Fatal("platform token is empty")
		}
		return out.Token
	}
	call := func(t *testing.T, token string) {
		client := w.as(token)
		rpc := func(body string) map[string]any {
			var out map[string]any
			decode(t, callT(t, client, http.MethodPost, "/api/v1/mcp", body, http.StatusOK), &out)
			return out
		}
		if out := rpc(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"rotation","version":"1"}}}`); out["result"] == nil {
			t.Fatalf("initialize = %v", out)
		}
		out := rpc(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"call_api","arguments":{"path":"/api/v1/mcp/status","jq":".enabled"}}}`)
		res, _ := out["result"].(map[string]any)
		content, _ := res["content"].([]any)
		if len(content) != 1 || content[0].(map[string]any)["text"] != "true" || res["isError"] != false {
			t.Fatalf("tools/call = %v", out)
		}
	}
	return row{cell: "I2",
		before: func(t *testing.T) {
			w.call(t, w.admin, http.MethodPut, "/api/v1/mcp/settings", map[string]bool{"enabled": true}, http.StatusOK)
			before = mint(t, "mcp-before")
			call(t, before)
		},
		after: func(t *testing.T, _ rotation) { call(t, before); call(t, mint(t, "mcp-after")) },
	}
}

// P2: readiness answers 200, before and after (the watch also asks it
// throughout the rotation).
func (w *world) rowReadiness() row {
	ready := func(t *testing.T) {
		if status, body := send(t, w.as(""), http.MethodGet, "/api/v1/readyz", nil); status != http.StatusOK {
			t.Fatalf("readyz = %d %s", status, body)
		}
	}
	return row{cell: "P2", before: ready, after: func(t *testing.T, _ rotation) { ready(t) }}
}

const (
	pluginBeforeID = "acme_before"
	pluginAfterID  = "acme_after"
)

// M6: a signed plugin package is installed before the rotation and is still
// installed after it; another is installed afterwards, and the first is
// uninstalled with the impact the server shows.
func (w *world) rowPlugins() row {
	install := func(t *testing.T, id string) {
		raw := extsign.Package(t, w.pluginPublisher, extsign.Minimal("acme", id, "1.0.0"))
		status, body := send(t, w.admin, http.MethodPost, "/api/v1/plugins/install", raw)
		var refusal struct {
			Code   string         `json:"code"`
			Params map[string]any `json:"params"`
		}
		if status != http.StatusConflict || json.Unmarshal(body, &refusal) != nil || refusal.Code != "PLUGIN_APPROVAL_REQUIRED" {
			t.Fatalf("install %s without approval = %d %s", id, status, body)
		}
		hash, _ := refusal.Params["approve_hash"].(string)
		w.call(t, w.admin, http.MethodPost, "/api/v1/plugins/install?"+url.Values{"approve": {hash}, "enable": {"false"}}.Encode(), raw, http.StatusOK)
	}
	listed := func(t *testing.T) map[string]bool {
		var page struct {
			Items []struct {
				ID      string `json:"id"`
				Enabled bool   `json:"enabled"`
			} `json:"items"`
		}
		decode(t, w.call(t, w.admin, http.MethodGet, "/api/v1/plugins", nil, http.StatusOK), &page)
		ids := map[string]bool{}
		for _, item := range page.Items {
			if (item.ID == pluginBeforeID || item.ID == pluginAfterID) && item.Enabled {
				t.Fatalf("plugin %s was installed with enable=false but is enabled", item.ID)
			}
			ids[item.ID] = true
		}
		return ids
	}
	return row{cell: "M6",
		before: func(t *testing.T) {
			install(t, pluginBeforeID)
			if !listed(t)[pluginBeforeID] {
				t.Fatal("the plugin installed before the rotation is not listed")
			}
		},
		after: func(t *testing.T, _ rotation) {
			if !listed(t)[pluginBeforeID] {
				t.Fatal("the plugin installed before the rotation is gone")
			}
			install(t, pluginAfterID)
			path := "/api/v1/plugins/" + pluginBeforeID
			status, body := send(t, w.admin, http.MethodDelete, path, nil)
			var refusal struct {
				Impact struct {
					Confirm string `json:"confirm"`
				} `json:"impact"`
			}
			if status != http.StatusConflict || json.Unmarshal(body, &refusal) != nil || refusal.Impact.Confirm == "" {
				t.Fatalf("uninstall without confirmation = %d %s", status, body)
			}
			w.call(t, w.admin, http.MethodDelete, path+"?"+url.Values{"confirm": {refusal.Impact.Confirm}}.Encode(), nil, http.StatusNoContent)
			if ids := listed(t); ids[pluginBeforeID] || !ids[pluginAfterID] {
				t.Fatalf("plugins after uninstall = %v", ids)
			}
		},
	}
}
