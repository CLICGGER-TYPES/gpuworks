// Package credentialrotation holds that rotating one credential — a node's
// token, an API key, the platform SSH key — leaves every other business of
// the platform serving: what was running keeps running, what was in flight
// finishes, and what is started afterwards works.
package credentialrotation

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/debuglog"
	"gpuworks.ai/gpuworks/internal/proto"
	serverapp "gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/extpkg/layout"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
	"gpuworks.ai/gpuworks/internal/testenv/extsign"
	"gpuworks.ai/gpuworks/internal/testenv/testport"
	"gpuworks.ai/gpuworks/pkg/extapi"
	fakehandler "gpuworks.ai/gpuworks/test/fake-engine/handler"
)

// Node names of the world. steady hosts most deployments and never has a
// credential of its own changed; rotated is the node whose token is
// regenerated; peer is a transfer target; pd hosts the PD deployments; rank0
// and rank1 the distributed ones; ssh is a node that went away and is reached
// over SSH only.
const (
	steadyNode  = "steady"
	rotatedNode = "rotated"
	peerNode    = "peer"
	pdNode      = "pd"
	rank0Node   = "rank0"
	rank1Node   = "rank1"
	sshNode     = "ssh"
	rank0Addr   = "10.42.0.10"
	rank1Addr   = "10.42.0.11"
)

// streamChunks and chunkDelay make a streamed answer on the steady node last
// streamChunks*chunkDelay, long enough to be in flight across the rotation; a
// non-streamed answer is immediate.
const (
	streamChunks = 80
	chunkDelay   = 200 * time.Millisecond
)

// world is the one platform every row runs on, built once: rows that share
// a server, nodes and deployments are what a rotation could disturb.
type world struct {
	t         *testing.T
	env       *testenv.Env
	hub       *testenv.ModelHub
	cloud     *cloudFixture
	sshd      *recordingSSHD
	collector *traceCollector
	llm       *toolCallingLLM
	// collectorURL and llmURL are where the trace collector and the
	// assistant's model listen.
	collectorURL, llmURL string
	configPath           string
	probeRoot            string

	// admin is a console session signed in before any rotation; every row
	// uses it, so a rotation that ended sessions would show in every row.
	admin *testenv.APIClient
	// keptKey is an API key nobody revokes; revokedKey is the one the
	// rotation revokes. Both are made through the console, as a user does.
	keptKey, revokedKey string

	// pluginPublisher signs the plugin packages the M6 row installs; the
	// server trusts its root.
	pluginPublisher *extsign.Publisher

	nodes map[string]*testenv.Node
	// starts counts the containers each node's runtime was asked to run, by
	// container name: an instance whose container was not run again is the
	// same process, whichever handle the agent reports it by.
	startsMu sync.Mutex
	starts   map[string]int
	model    *store.Model
	// steadyChat is the deployment every gateway probe asks.
	steadyChat uint
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, nodes: map[string]*testenv.Node{}, starts: map[string]int{}}
	w.hub = testenv.FakeModelHub(t)
	w.collector = &traceCollector{ids: map[string]bool{}}
	collector := newHTTPServer(t, w.collector)
	w.llm = &toolCallingLLM{}
	llm := newHTTPServer(t, w.llm)
	w.sshd = newRecordingSSHD(t)
	w.cloud = newCloudFixture(t)
	w.probeRoot = t.TempDir()
	w.configPath = filepath.Join(t.TempDir(), serverconfig.FileName)
	// The file is what decides private outbound access once a config path
	// is set: the model hub, the trace collector, the scripted LLM, the
	// Cloud API and the benchmarked engines all listen on loopback.
	writeFile(t, w.configPath, "usage_report: false\nauto_check_updates: false\noutbound_allow_private_hosts:\n  - 127.0.0.1\n")
	w.collectorURL, w.llmURL = collector.URL, llm.URL
	pluginRoot := extsign.NewRoot(t, "1")
	w.pluginPublisher = extsign.NewPublisher(t, "acme", nil, pluginRoot)
	// Installed plugin packages are read-only; registered before the
	// server, this runs after it stopped and before the directory goes.
	var dataRoot string
	t.Cleanup(func() {
		if dataRoot != "" {
			_ = layout.RemoveAll(dataRoot)
		}
	})
	w.env = w.cloud.newEnv(t, func(cfg *serverapp.Config) {
		// A concrete port: a run the server sends reaches the gateway through
		// the loopback address the server derives from its listen address,
		// which an ephemeral ":0" would leave without a port.
		cfg.Addr = testport.Address(t)
		cfg.PluginRoots = []extapi.PublicKey{pluginRoot.Public}
		// M6 installs these two signed fixtures disabled. Keep the approval
		// and rotation checks runnable on hosts without Landlock.
		cfg.Plugins.AllowUnsandboxed = []string{pluginBeforeID, pluginAfterID}
		// A served server has a debug tee (the CLI makes one); without it
		// diagnostics are off.
		cfg.DebugLog = debuglog.New(slog.DiscardHandler)
		cfg.ConfigPath = w.configPath
		cfg.UsageReportOff, cfg.ManualUpdateChecks = true, true
		cfg.ModelEndpoint = w.hub.Endpoint
		cfg.OutboundAllowPrivateHosts = []string{"127.0.0.1"}
		cfg.StorageProbeRoots = []string{w.probeRoot}
		// Recovery runs, but only when asked: the ssh node is probed by the
		// operator's trigger, never by the background round.
		cfg.RecoveryEnabled, cfg.RecoveryGracePeriod = true, time.Hour
		// The server dials a server_dial node when asked to (the M4 row
		// does), not on a background round that would hide whether a
		// session was dialled again.
		cfg.ServerDialReconnectInterval = time.Hour
	})
	dataRoot = w.env.DataDir()
	w.env.SetControllerRetryPolicy(100*time.Millisecond, 10)
	w.addNodes()
	w.admin = w.env.API(t)
	w.admin.Client.Timeout = 30 * time.Second
	w.keptKey = w.createAPIKey("kept-key")
	w.revokedKey = w.createAPIKey("revoked-key")
	w.model = w.fixtureModel()
	w.steadyChat = w.deploy(t, map[string]any{"node_uuid": w.node(steadyNode).UUID, "served_name": "steady"})
	w.running(t, w.steadyChat, 1)
	w.chat(t, w.keptKey, "steady")
	return w
}

func (w *world) addNodes() {
	t := w.t
	gpu := testenv.GPUSpec{Model: "A100", VRAMMB: 24576}
	// Every node has its own engine port range, as separate machines have
	// their own port spaces: otherwise two nodes are handed the same port and
	// the second launch is refused for a port only the other node's engine
	// holds, which C13 can only count as no data.
	own := testenv.WithOwnEnginePorts()
	w.nodes[steadyNode] = w.env.AddNode(steadyNode, testenv.WithGPUs(12, gpu), testenv.WithDriverName("docker"), own)
	// Every engine on the steady node streams slowly, so a streamed answer
	// can span the rotation; it is otherwise the default fake engine.
	w.nodes[steadyNode].Driver.SetEngineHandler(func(inst testenv.EngineInstance) http.Handler {
		return fakehandler.New(fakehandler.Options{Model: inst.Model, ResponseText: "steady answer", PromptTokens: 4, CompletionTokens: 2,
			StreamChunks: streamChunks, TPOTDelay: chunkDelay})
	})
	// The rotated node's last card is the C13 pair's alone (residencyCard).
	w.nodes[rotatedNode] = w.env.AddNode(rotatedNode, testenv.WithGPUs(residencyCard+1, gpu), testenv.WithDriverName("docker"), own)
	w.nodes[peerNode] = w.env.AddNode(peerNode, testenv.WithGPUs(2, gpu), testenv.WithDriverName("docker"), own)
	w.nodes[pdNode] = w.env.AddNode(pdNode, testenv.WithGPUs(4, gpu), testenv.WithDriverName("docker"), own)
	w.nodes[rank0Node] = w.env.AddNode(rank0Node, testenv.WithGPUs(2, gpu), testenv.WithDriverName("docker"), own, testenv.WithManagementAddress(rank0Addr))
	w.nodes[rank1Node] = w.env.AddNode(rank1Node, testenv.WithGPUs(2, gpu), testenv.WithDriverName("docker"), own, testenv.WithManagementAddress(rank1Addr))
	w.nodes[sshNode] = w.env.AddNode(sshNode, testenv.WithGPUs(1, gpu), testenv.WithDriverName("docker"), own)
	for name, node := range w.nodes {
		node.Driver.AfterRun(func(spec runtime.WorkloadSpec) {
			w.startsMu.Lock()
			w.starts[spec.Name]++
			w.startsMu.Unlock()
		})
		w.env.WaitNodeOnline(t, name)
		w.env.WaitNodeGPUs(t, name, len(node.Prober.GPUs))
	}
}

// fixtureModel is a model every node holds a copy of. The steady and rotated
// nodes' copies carry a tokenizer: a run from the steady node reads it there,
// and a server-sent benchmark fetches the rotated node's over the data lane
// (file.large_read).
func (w *world) fixtureModel() *store.Model {
	t := w.t
	model, err := w.env.Store().UpsertModel(&store.Model{
		Source: "huggingface", SourceID: "rotation/qwen3-4b-fake", Revision: "main", Name: "qwen3-4b-fake", Arch: "Qwen3ForCausalLM", WeightBytes: 1 << 30,
		Operations: `[{"type":"openai.chat","endpoint":"/v1/chat/completions"}]`,
		Meta:       `{"model_type":"qwen3","architectures":["Qwen3ForCausalLM"],"num_hidden_layers":1,"hidden_size":256,"num_attention_heads":8,"num_key_value_heads":8,"max_position_embeddings":2048}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	for name := range w.nodes {
		dir := testenv.ModelDir(t, "model-on-"+name)
		if name == steadyNode || name == rotatedNode {
			writeFile(t, filepath.Join(dir, "tokenizer.json"), `{"model":{"vocab":{"a":0,"b":1}}}`)
		}
		if _, err := w.env.Store().UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: w.nodeRow(t, name).ID, State: proto.MFPresent, Path: dir}); err != nil {
			t.Fatal(err)
		}
	}
	return model
}

func (w *world) node(name string) *testenv.Node { return w.nodes[name] }

func (w *world) nodeRow(t testing.TB, name string) *store.Node {
	t.Helper()
	row, err := w.env.Store().NodeByUUID(w.nodes[name].UUID)
	if err != nil {
		t.Fatalf("node %s: %v", name, err)
	}
	return row
}

func (w *world) createAPIKey(name string) string {
	t := w.t
	t.Helper()
	var out struct {
		Key string `json:"key"`
	}
	decode(w.t, w.call(t, w.admin, http.MethodPost, "/api/v1/apikeys", map[string]any{"name": name}, http.StatusCreated), &out)
	if out.Key == "" {
		w.t.Fatalf("API key %s has no key", name)
	}
	return out.Key
}

// call sends a JSON request with client's credentials and fails t (the
// subtest asking, never the parent) unless the answer has one of the wanted
// statuses; it returns the body.
func (w *world) call(t testing.TB, client *testenv.APIClient, method, path string, body any, want ...int) []byte {
	t.Helper()
	return callT(t, client, method, path, body, want...)
}

func callT(t testing.TB, client *testenv.APIClient, method, path string, body any, want ...int) []byte {
	t.Helper()
	status, raw := send(t, client, method, path, body)
	for _, code := range want {
		if status == code {
			return raw
		}
	}
	t.Fatalf("%s %s = %d %s, want %v", method, path, status, raw, want)
	return nil
}

// send is call without a verdict.
func send(t testing.TB, client *testenv.APIClient, method, path string, body any) (int, []byte) {
	t.Helper()
	// A []byte is a file a client uploads as it is; anything else is JSON.
	var reader io.Reader
	contentType := "application/json"
	switch b := body.(type) {
	case nil:
	case []byte:
		reader, contentType = bytes.NewReader(b), "application/octet-stream"
	case string:
		reader = strings.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, client.BaseURL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if reader != nil {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: read: %v", method, path, err)
	}
	return resp.StatusCode, raw
}

// as is a client that presents bearer instead of the console session.
func (w *world) as(bearer string) *testenv.APIClient {
	return &testenv.APIClient{Client: &http.Client{Timeout: 30 * time.Second}, BaseURL: w.env.URL(), Token: bearer}
}

// gateway sends an OpenAI request with key and returns status and body.
func (w *world) gateway(t testing.TB, key, method, path string, body any) (int, []byte) {
	t.Helper()
	return send(t, w.as(key), method, path, body)
}

// chat asks served once through the gateway with key and fails t unless it
// answers; it returns the request id the gateway gave the request.
func (w *world) chat(t testing.TB, key, served string) string {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"model": served, "messages": []map[string]string{{"role": "user", "content": "hi"}}})
	req, _ := http.NewRequest(http.MethodPost, w.env.URL()+"/v1/chat/completions", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("chat %s: %v", served, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var answer struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &answer) != nil || len(answer.Choices) != 1 || answer.Choices[0].Message.Content == "" {
		t.Fatalf("chat %s = %d %s", served, resp.StatusCode, body)
	}
	id := resp.Header.Get("X-Request-ID")
	if id == "" {
		t.Fatalf("chat %s has no request id", served)
	}
	return id
}

// deploy creates a deployment through the console and returns its id.
func (w *world) deploy(t testing.TB, body map[string]any) uint {
	t.Helper()
	if _, ok := body["quick_params"]; !ok {
		body["quick_params"] = map[string]any{"max_model_len": 512}
	}
	for key, value := range map[string]any{"model_id": w.model.ID, "engine": "vllm", "image": "gpuworks/fake-engine:test"} {
		if _, ok := body[key]; !ok {
			body[key] = value
		}
	}
	var created struct {
		ID uint `json:"id"`
	}
	decode(t, callT(t, w.admin, http.MethodPost, "/api/v1/deployments", body, http.StatusCreated), &created)
	if created.ID == 0 {
		t.Fatalf("deployment %v has no id", body)
	}
	return created.ID
}

// running waits until deployment id has want running instances and returns
// them.
func (w *world) running(t testing.TB, id uint, want int) []store.Instance {
	t.Helper()
	var got []store.Instance
	var last string
	ok := w.env.EventuallyNoFail(90*time.Second, func() bool {
		rows, err := w.env.Store().InstancesForDeployment(id)
		if err != nil {
			last = err.Error()
			return false
		}
		got = got[:0]
		states := []string{}
		for _, row := range rows {
			states = append(states, row.State)
			if row.State == proto.InstRunning {
				got = append(got, row)
			}
		}
		last = strings.Join(states, ",")
		return len(got) == want
	})
	if !ok {
		t.Fatalf("deployment %d: %d running instances wanted, states %s", id, want, last)
	}
	return got
}

// started returns how many times the container of instance uuid was run.
func (w *world) started(uuid string) int {
	w.startsMu.Lock()
	defer w.startsMu.Unlock()
	return w.starts[containerName(uuid)]
}

// kept is a deployment's running instances and how often each one's
// container had been run, to hold against later.
type kept struct {
	instances []store.Instance
	starts    map[string]int
}

func (w *world) keep(instances []store.Instance) kept {
	k := kept{instances: instances, starts: map[string]int{}}
	for _, inst := range instances {
		k.starts[inst.UUID] = w.started(inst.UUID)
	}
	return k
}

// stillRunning holds that the instances a deployment had before are the
// ones it has now: same rows, still running, on the same nodes, and none of
// their containers run again.
func (w *world) stillRunning(t testing.TB, id uint, before kept) {
	t.Helper()
	now := w.running(t, id, len(before.instances))
	byUUID := map[string]store.Instance{}
	for _, inst := range now {
		byUUID[inst.UUID] = inst
	}
	for _, inst := range before.instances {
		got, ok := byUUID[inst.UUID]
		if !ok || got.NodeID != inst.NodeID || got.State != proto.InstRunning {
			t.Fatalf("deployment %d: instance %s is not running now: %+v", id, inst.UUID, now)
		}
		if n := w.started(inst.UUID); n != before.starts[inst.UUID] {
			t.Fatalf("deployment %d: the container of instance %s was run %d times, %d before", id, inst.UUID, n, before.starts[inst.UUID])
		}
	}
}

func (w *world) deleteDeployment(t testing.TB, id uint) {
	t.Helper()
	callT(t, w.admin, http.MethodDelete, fmt.Sprintf("/api/v1/deployments/%d", id), nil, http.StatusOK, http.StatusAccepted, http.StatusNoContent)
	ok := w.env.EventuallyNoFail(60*time.Second, func() bool {
		_, err := w.env.Store().GetDeployment(id)
		return err != nil
	})
	if !ok {
		t.Fatalf("deployment %d was not deleted", id)
	}
}

func decode(t testing.TB, raw []byte, out any) {
	t.Helper()
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("decode %T: %v: %s", out, err, raw)
	}
}

func writeFile(t testing.TB, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func query(values map[string]string) string {
	q := url.Values{}
	for k, v := range values {
		q.Set(k, v)
	}
	return q.Encode()
}
