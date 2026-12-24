package main

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/testenv/testport"
)

// engineProcess is one fake-engine process of a test, with its output.
type engineProcess struct {
	cmd    *exec.Cmd
	mu     sync.Mutex
	out    bytes.Buffer
	exited chan struct{}
	err    error
}

func (p *engineProcess) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out.Write(b)
}

func (p *engineProcess) output() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out.String()
}

func buildEngine(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "fake-engine")
	if out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return binary
}

func fixtureModel(t *testing.T) string {
	t.Helper()
	model := filepath.Join(t.TempDir(), "model")
	if err := os.Mkdir(model, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(model, "config.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return model
}

func startEngine(t *testing.T, binary string, env []string, args ...string) *engineProcess {
	t.Helper()
	p := &engineProcess{exited: make(chan struct{})}
	p.cmd = exec.Command(binary, args...)
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "FAKE_ENGINE_") && !strings.HasPrefix(value, "TMPDIR=") {
			p.cmd.Env = append(p.cmd.Env, value)
		}
	}
	p.cmd.Env = append(append(p.cmd.Env, "TMPDIR="+t.TempDir()), env...)
	p.cmd.Stdout, p.cmd.Stderr = p, p
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.err = p.cmd.Wait(); close(p.exited) }()
	t.Cleanup(func() {
		_ = p.cmd.Process.Kill()
		<-p.exited
		if t.Failed() {
			t.Logf("%s output:\n%s", strings.Join(args, " "), p.output())
		}
	})
	return p
}

func (p *engineProcess) waitExit(t *testing.T, within time.Duration) int {
	t.Helper()
	select {
	case <-p.exited:
		return p.cmd.ProcessState.ExitCode()
	case <-time.After(within):
		t.Fatalf("the engine did not exit within %s; output:\n%s", within, p.output())
	}
	return 0
}

func (p *engineProcess) running() bool {
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

// The head binds both listeners on all interfaces. Pick distinct ports before
// it starts: closing a port-0 listener lets the kernel hand it straight back.
func twoNodePorts(t *testing.T) (api, rendezvous int) {
	t.Helper()
	return testport.Port(t, ""), testport.Port(t, "")
}

func httpStatus(url string) int {
	client := http.Client{Timeout: time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

func waitStatus(t *testing.T, url string, want int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if httpStatus(url) == want {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("%s never answered %d", url, want)
}

// The commands the platform generates for a two-node vLLM deployment (see
// internal/server/deploy's distributed command contract), run as two
// processes: the head serves nothing until its headless worker has joined,
// then serves the OpenAI API; the worker serves no HTTP. Killing the worker
// ends the group: the head exits non-zero, saying which rank it lost, as
// vLLM's API server does when its engine core dies.
func TestBinaryTwoNodeVLLMGroup(t *testing.T) {
	binary, model := buildEngine(t), fixtureModel(t)
	apiPort, masterPort := twoNodePorts(t)
	common := fmt.Sprintf("--tensor-parallel-size 1 --pipeline-parallel-size 2 --distributed-executor-backend mp --nnodes 2 --master-addr 127.0.0.1 --master-port %d", masterPort)
	head := startEngine(t, binary, nil, strings.Fields(fmt.Sprintf("serve %s --served-model-name group --host 127.0.0.1 --port %d %s --node-rank 0", model, apiPort, common))...)
	health := fmt.Sprintf("http://127.0.0.1:%d/health", apiPort)
	time.Sleep(500 * time.Millisecond)
	if !head.running() {
		t.Fatalf("the head exited while waiting for its worker:\n%s", head.output())
	}
	if got := httpStatus(health); got != 0 {
		t.Fatalf("the head answered %d before its worker joined", got)
	}
	worker := startEngine(t, binary, nil, strings.Fields(fmt.Sprintf("serve %s %s --node-rank 1 --headless", model, common))...)
	waitStatus(t, health, http.StatusOK, 10*time.Second)
	chat := fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", apiPort)
	resp, err := http.Post(chat, "application/json", strings.NewReader(`{"model":"group","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat through the head = %d", resp.StatusCode)
	}
	if out := worker.output(); !strings.Contains(out, "serves no API") || strings.Contains(out, "Starting fake-engine API server") {
		t.Fatalf("the headless worker started an API server:\n%s", out)
	}
	if err := worker.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if code := head.waitExit(t, 5*time.Second); code != 1 {
		t.Fatalf("the head exited %d after losing its worker, want 1", code)
	}
	if out := head.output(); !strings.Contains(out, "lost node rank 1") {
		t.Fatalf("the head did not say which rank it lost:\n%s", out)
	}
}

var dummyHealthAddr = regexp.MustCompile(`dummy health check server on ([0-9.]+:[0-9]+)`)

// SGLang's commands: the follower is given --port 0 and serves only SGLang's
// dummy health server there; the leader serves the API once the follower has
// joined. A leader that dies ends the follower.
func TestBinaryTwoNodeSGLangGroup(t *testing.T) {
	binary, model := buildEngine(t), fixtureModel(t)
	apiPort, distPort := twoNodePorts(t)
	common := fmt.Sprintf("--dialect sglang launch_server --model-path %s --tp-size 2 --nnodes 2 --dist-init-addr 127.0.0.1:%d", model, distPort)
	env := []string{"FAKE_ENGINE_DIST_LOSS_TIMEOUT=2s"}
	head := startEngine(t, binary, env, strings.Fields(fmt.Sprintf("%s --host 127.0.0.1 --port %d --served-model-name group --node-rank 0", common, apiPort))...)
	follower := startEngine(t, binary, env, strings.Fields(common+" --host 127.0.0.1 --port 0 --node-rank 1")...)
	waitStatus(t, fmt.Sprintf("http://127.0.0.1:%d/v1/models", apiPort), http.StatusOK, 10*time.Second)
	var addr string
	for deadline := time.Now().Add(5 * time.Second); addr == "" && time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		if match := dummyHealthAddr.FindStringSubmatch(follower.output()); match != nil {
			addr = match[1]
		}
	}
	if addr == "" {
		t.Fatalf("the follower never started its health server:\n%s", follower.output())
	}
	for path, want := range map[string]int{"/health": 200, "/health_generate": 200, "/ping": 200, "/v1/models": 404, "/metrics": 404} {
		if got := httpStatus("http://" + addr + path); got != want {
			t.Fatalf("follower %s = %d, want %d", path, got, want)
		}
	}
	if err := head.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if code := follower.waitExit(t, 5*time.Second); code != 1 {
		t.Fatalf("the follower exited %d after losing its leader, want 1", code)
	}
	if out := follower.output(); !strings.Contains(out, "lost the leader at 127.0.0.1:") {
		t.Fatalf("the follower did not say it lost its leader:\n%s", out)
	}
}

// A refused launch never starts: the process exits with the engine's status
// and words, before serving or listening on anything.
func TestBinaryRefusesAnInvalidGroupLaunch(t *testing.T) {
	binary, model := buildEngine(t), fixtureModel(t)
	for _, tc := range []struct {
		args string
		code int
		want string
	}{
		{"serve " + model + " --nnodes 2 --node-rank 1 --headless --tensor-parallel-size 3", 1, "must evenly divide the total world size (3)"},
		{"serve " + model + " --nnodes two", 2, "invalid int value: 'two'"},
		{"--dialect sglang launch_server --model-path " + model + " --nnodes 2 --tp-size 2 --headless", 2, "unrecognized arguments: --headless"},
	} {
		p := startEngine(t, binary, nil, strings.Fields(tc.args)...)
		if code := p.waitExit(t, 5*time.Second); code != tc.code {
			t.Fatalf("%s: exit %d, want %d\n%s", tc.args, code, tc.code, p.output())
		}
		if out := p.output(); !strings.Contains(out, tc.want) {
			t.Fatalf("%s: output does not say %q:\n%s", tc.args, tc.want, out)
		}
	}
}
