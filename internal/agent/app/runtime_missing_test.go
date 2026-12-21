package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/agent/runtime/kube"
	"gpuworks.ai/gpuworks/internal/agent/runtime/kube/kubeapi"
	"gpuworks.ai/gpuworks/internal/agent/runtime/kube/kubeapi/kubefake"
	"gpuworks.ai/gpuworks/internal/agent/runtime/recording"
	"gpuworks.ai/gpuworks/internal/proto"
)

// A node told to run on Kubernetes whose API server does not answer has no
// runtime, and says so (ADR 0097): what the agent tells the server is the
// code for why, not an empty runtime the server must read as "unknown".

// kubeBuilder stands in for kube.FromEnvironment: the driver it builds
// talks to api, as the pod's in-cluster client would.
func kubeBuilder(api *kubeapi.Client) func(string, func(context.Context) (map[int]string, error), func(context.Context) (map[int]string, error), func(context.Context) (map[int][]string, error), *slog.Logger) (*kube.Driver, error) {
	return func(stateDir string, _, _ func(context.Context) (map[int]string, error), _ func(context.Context) (map[int][]string, error), log *slog.Logger) (*kube.Driver, error) {
		return kube.New(kube.Options{API: api, Namespace: "gpuworks-system", NodeName: "node-1", PodName: "agent-pod", StateDir: stateDir, Log: log}), nil
	}
}

// useKubeBuilder replaces how the agent builds its kube driver for the test.
func useKubeBuilder(t *testing.T, build func(string, func(context.Context) (map[int]string, error), func(context.Context) (map[int]string, error), func(context.Context) (map[int][]string, error), *slog.Logger) (*kube.Driver, error)) {
	t.Helper()
	previous := kubeFromEnvironment
	kubeFromEnvironment = build
	t.Cleanup(func() { kubeFromEnvironment = previous })
}

// unreachableAPI is a client for an API server that refuses connections.
func unreachableAPI(t *testing.T) *kubeapi.Client {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	return kubeapi.New(url, func() (string, error) { return "sa-token", nil }, http.DefaultClient)
}

func newForcedNode(t *testing.T, force string) *NodeRuntime {
	t.Helper()
	return newNodeRuntime(slog.New(slog.DiscardHandler), nil, filepath.Join(t.TempDir(), "models"), force, &gpu.SMIProber{}, nil)
}

func TestAForcedRuntimeThatDidNotComeUpIsReportedWithItsCause(t *testing.T) {
	refusing := kubefake.New(t, "gpuworks-system", "node-1")
	refusing.FailNext["GET /api/v1/nodes/"] = http.StatusForbidden
	cases := []struct {
		name  string
		force string
		build func(string, func(context.Context) (map[int]string, error), func(context.Context) (map[int]string, error), func(context.Context) (map[int][]string, error), *slog.Logger) (*kube.Driver, error)
		want  string
	}{
		{"the API server does not answer", kube.DriverName, kubeBuilder(unreachableAPI(t)), proto.RuntimeUnavailableUnreachable},
		{"the API server refuses the service account", kube.DriverName, kubeBuilder(refusing.Client()), proto.RuntimeUnavailableSetupFailed},
		{"the pod's environment is incomplete", kube.DriverName, func(string, func(context.Context) (map[int]string, error), func(context.Context) (map[int]string, error), func(context.Context) (map[int][]string, error), *slog.Logger) (*kube.Driver, error) {
			return nil, errors.New("GPUWORKS_KUBE_NAMESPACE must be set")
		}, proto.RuntimeUnavailableSetupFailed},
		{"no such driver", "bogus", nil, proto.RuntimeUnavailableSetupFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.build != nil {
				useKubeBuilder(t, c.build)
			}
			n := newForcedNode(t, c.force)
			if n.engine != nil {
				t.Fatal("an engine was built without a runtime")
			}
			plugin, blocked := n.RuntimeGPU(context.Background())
			if plugin != "" || blocked != c.want || n.RuntimeDriverName() != "" {
				t.Fatalf("report = driver %q plugin %q blocked %q, want no driver and %q", n.RuntimeDriverName(), plugin, blocked, c.want)
			}
		})
	}
}

// An agent told to run no runtime, or one that has one, reports no cause.
func TestNoCauseWithoutAForcedRuntimeThatFailed(t *testing.T) {
	if _, blocked := newForcedNode(t, "none").RuntimeGPU(context.Background()); blocked != "" {
		t.Fatalf("--driver=none reported %q", blocked)
	}
	withEngine := newNodeRuntime(slog.New(slog.DiscardHandler), recording.New(filepath.Join(t.TempDir(), "rec.jsonl")),
		filepath.Join(t.TempDir(), "models"), "docker", &gpu.SMIProber{}, nil)
	if withEngine.runtimeCtl.choice.missingRuntime().code != "" {
		t.Fatal("a node with a runtime records one as missing")
	}
}

// statusCapture records what the agent reports about instances.
type statusCapture struct {
	mu   sync.Mutex
	sent []proto.InstanceStatus
}

func (c *statusCapture) send(kind string, body any) error {
	if kind == proto.TStatusInstance {
		c.mu.Lock()
		c.sent = append(c.sent, body.(proto.InstanceStatus))
		c.mu.Unlock()
	}
	return nil
}

func (c *statusCapture) reports() []proto.InstanceStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]proto.InstanceStatus(nil), c.sent...)
}

// Without an engine the agent can check nothing: a removal is answered as
// still pending with the reason, never as stopped; a desired instance is not
// answered at all, because a pod may still run it behind the API server.
func TestAnAgentWithoutARuntimeAnswersRemovalsWithItsReasonAndNeverStopped(t *testing.T) {
	useKubeBuilder(t, kubeBuilder(unreachableAPI(t)))
	n := newForcedNode(t, kube.DriverName)
	capture := &statusCapture{}
	n.Bind(capture.send)
	running := proto.InstanceDesiredState{UUID: "running-in-a-pod", DesiredState: "running", Image: "example.test/model:tag"}
	n.OnStateSync(context.Background(), proto.DesiredState{Instances: []proto.InstanceDesiredState{running}})
	n.OnStateUpdate(context.Background(), proto.StateUpdate{
		Instances:        []proto.InstanceDesiredState{{UUID: "sleep-order", DesiredState: "running", DesiredSleep: 1}},
		RemovedInstances: []string{"being-removed"},
	})
	got := capture.reports()
	if len(got) != 1 {
		t.Fatalf("reports = %+v, want exactly the removal answered", got)
	}
	st := got[0]
	if st.UUID != "being-removed" || st.State != proto.InstRemoving || st.RuntimeFailure == nil ||
		st.RuntimeFailure.Code != proto.ErrorContainerRuntimeUnavailable || st.RuntimeFailure.Runtime != kube.DriverName ||
		st.RuntimeFailure.Detail == "" || st.Message == "" {
		t.Fatalf("removal answered %+v (failure %+v), want removing with CONTAINER_RUNTIME_UNAVAILABLE naming kube and why", st, st.RuntimeFailure)
	}
}

// A node with no runtime because it was told to run none answers nothing:
// it never had a runtime to wait for, and is not cordoned for it.
func TestADriverNoneNodeAnswersNoRemoval(t *testing.T) {
	n := newForcedNode(t, "none")
	capture := &statusCapture{}
	n.Bind(capture.send)
	n.OnStateUpdate(context.Background(), proto.StateUpdate{RemovedInstances: []string{"x"}})
	if got := capture.reports(); len(got) != 0 {
		t.Fatalf("reports = %+v", got)
	}
}

// waitRecorder drives the retry's clock: every wait fires at once and the
// requested delays are kept.
type waitRecorder struct {
	mu     sync.Mutex
	delays []time.Duration
}

func (w *waitRecorder) after(d time.Duration) <-chan time.Time {
	w.mu.Lock()
	w.delays = append(w.delays, d)
	w.mu.Unlock()
	ch := make(chan time.Time, 1)
	ch <- time.Now()
	return ch
}

func failingSelection(code string) runtimeSelection {
	return runtimeSelection{missing: runtimeMissing{driver: kube.DriverName, code: code, detail: "read the agent's node: " + code}}
}

// noJitter makes the retry's delays exact for the duration of the test.
func noJitter(t *testing.T) {
	t.Helper()
	previous := forcedRuntimeJitter
	forcedRuntimeJitter = func(d time.Duration) time.Duration { return d }
	t.Cleanup(func() { forcedRuntimeJitter = previous })
}

func TestTheForcedRuntimeIsRetriedWithBackoffAndInstalledOnceItAnswers(t *testing.T) {
	noJitter(t)
	var c runtimeChoice
	c.setMissing(failingSelection(proto.RuntimeUnavailableUnreachable).missing)
	answers := []runtimeSelection{
		failingSelection(proto.RuntimeUnavailableUnreachable),
		failingSelection(proto.RuntimeUnavailableSetupFailed),
		failingSelection(proto.RuntimeUnavailableUnreachable),
		{driver: recording.New(filepath.Join(t.TempDir(), "rec.jsonl"))},
	}
	attempts := 0
	var codes []string
	detect := func(ctx context.Context) runtimeSelection {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("an attempt has no time limit")
		}
		codes = append(codes, c.missingRuntime().code)
		answer := answers[attempts]
		attempts++
		return answer
	}
	var carried []time.Duration
	clock := &waitRecorder{}
	c.waitForRuntime(context.Background(), slog.New(slog.DiscardHandler), forcedRuntimeRetryFirst, detect, clock.after, func(next time.Duration) error {
		carried = append(carried, next)
		return nil
	})
	if attempts != 4 || len(carried) != 1 {
		t.Fatalf("attempts %d restarts %d, want 4 and exactly one restart", attempts, len(carried))
	}
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second}
	if fmt.Sprint(clock.delays) != fmt.Sprint(want) {
		t.Fatalf("delays = %v, want %v", clock.delays, want)
	}
	// The restarted process goes on from where the backoff was, not from
	// the first delay.
	if carried[0] != time.Minute {
		t.Fatalf("carried across the restart = %v, want %v", carried[0], time.Minute)
	}
	// The reported cause follows what the last attempt found.
	if codes[2] != proto.RuntimeUnavailableSetupFailed || codes[3] != proto.RuntimeUnavailableUnreachable {
		t.Fatalf("cause before each attempt = %v", codes)
	}
}

// A restart that fails leaves the agent as it was: still no runtime, still
// asking, with the backoff going on (capped at a minute); the next answer
// tries the restart again, once.
func TestAFailedRestartKeepsRetrying(t *testing.T) {
	noJitter(t)
	var c runtimeChoice
	c.setMissing(failingSelection(proto.RuntimeUnavailableUnreachable).missing)
	attempts := 0
	detect := func(context.Context) runtimeSelection {
		attempts++
		if attempts == 5 || attempts == 8 {
			return runtimeSelection{driver: recording.New(filepath.Join(t.TempDir(), "rec.jsonl"))}
		}
		return failingSelection(proto.RuntimeUnavailableUnreachable)
	}
	restarts := 0
	restart := func(time.Duration) error {
		restarts++
		if restarts == 1 {
			return errors.New("exec format error")
		}
		return nil
	}
	clock := &waitRecorder{}
	c.waitForRuntime(context.Background(), slog.New(slog.DiscardHandler), forcedRuntimeRetryFirst, detect, clock.after, restart)
	if attempts != 8 || restarts != 2 {
		t.Fatalf("attempts %d restarts %d, want one restart per answer and the second to end the wait", attempts, restarts)
	}
	if last := clock.delays[len(clock.delays)-1]; last != time.Minute {
		t.Fatalf("delays = %v, want them capped at a minute", clock.delays)
	}
	if c.missingRuntime().code == "" {
		t.Fatal("a failed restart cleared the missing runtime")
	}
}

// Each wait is moved by up to a fifth either way, so agents that lost the
// same API server at the same moment do not ask it, and restart, in step.
func TestTheRetryIsJittered(t *testing.T) {
	seen := map[time.Duration]bool{}
	for range 200 {
		d := forcedRuntimeJitter(10 * time.Second)
		if d < 8*time.Second || d > 12*time.Second {
			t.Fatalf("jittered 10s to %v, want within 8s..12s", d)
		}
		seen[d] = true
	}
	if len(seen) < 10 {
		t.Fatalf("200 jittered waits took %d values; the wait is not jittered", len(seen))
	}
	if d := forcedRuntimeJitter(0); d != 0 {
		t.Fatalf("jittered 0 to %v", d)
	}
}

// The backoff a restart was made at reaches the next process (an API server
// that answers once and then not again must not make the agent restart
// every five seconds), and is read once: a process started by anything else
// begins from the first delay.
func TestTheBackoffOutlivesARestart(t *testing.T) {
	noJitter(t)
	t.Setenv(forcedRuntimeRetryEnv, "")
	if got := takeCarriedRetry(); got != forcedRuntimeRetryFirst {
		t.Fatalf("no carried delay: %v, want %v", got, forcedRuntimeRetryFirst)
	}
	for value, want := range map[string]time.Duration{
		"40s": 40 * time.Second, "10m": forcedRuntimeRetryMax, "1ms": forcedRuntimeRetryFirst, "nonsense": forcedRuntimeRetryFirst,
	} {
		t.Setenv(forcedRuntimeRetryEnv, value)
		if got := takeCarriedRetry(); got != want {
			t.Fatalf("carried %q: %v, want %v", value, got, want)
		}
		if _, set := os.LookupEnv(forcedRuntimeRetryEnv); set {
			t.Fatalf("carried %q was left for a later process", value)
		}
	}

	// Through the restart the wait makes: the delay is in the environment
	// the exec passes on, and gone again when the exec fails.
	var c runtimeChoice
	c.setMissing(failingSelection(proto.RuntimeUnavailableUnreachable).missing)
	answered := func(context.Context) runtimeSelection {
		return runtimeSelection{driver: recording.New(filepath.Join(t.TempDir(), "rec.jsonl"))}
	}
	var inEnv []string
	restart := carryingRestart(func() error {
		inEnv = append(inEnv, os.Getenv(forcedRuntimeRetryEnv))
		if len(inEnv) == 1 {
			return errors.New("exec format error")
		}
		return nil
	})
	clock := &waitRecorder{}
	c.waitForRuntime(context.Background(), slog.New(slog.DiscardHandler), 20*time.Second, answered, clock.after, restart)
	if fmt.Sprint(inEnv) != "[40s 1m0s]" {
		t.Fatalf("environment at each exec = %v, want the backoff at that point", inEnv)
	}
	if _, set := os.LookupEnv(forcedRuntimeRetryEnv); !set {
		t.Fatal("the successful exec's environment was cleared behind it")
	}
	os.Unsetenv(forcedRuntimeRetryEnv)
	if fmt.Sprint(clock.delays) != "[20s 40s]" {
		t.Fatalf("delays = %v, want the carried delay first", clock.delays)
	}
}

// The wait ends with the agent: no attempt and no restart after its context
// is done, whether it is waiting or asking.
func TestTheRuntimeWaitEndsWithTheAgent(t *testing.T) {
	var c runtimeChoice
	c.setMissing(failingSelection(proto.RuntimeUnavailableUnreachable).missing)
	ctx, cancel := context.WithCancel(context.Background())
	never := func(time.Duration) <-chan time.Time { return make(chan time.Time) }
	done := make(chan struct{})
	go func() {
		c.waitForRuntime(ctx, slog.New(slog.DiscardHandler), forcedRuntimeRetryFirst, func(context.Context) runtimeSelection {
			t.Error("asked while waiting")
			return runtimeSelection{}
		}, never, func(time.Duration) error { t.Error("restarted"); return nil })
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the wait outlived its context")
	}

	// Cancelled during an attempt that then answers: no restart.
	ctx, cancel = context.WithCancel(context.Background())
	clock := &waitRecorder{}
	c.waitForRuntime(ctx, slog.New(slog.DiscardHandler), forcedRuntimeRetryFirst, func(context.Context) runtimeSelection {
		cancel()
		return runtimeSelection{driver: recording.New(filepath.Join(t.TempDir(), "rec.jsonl"))}
	}, clock.after, func(time.Duration) error { t.Error("restarted after the agent stopped"); return nil })
}

// switchableAPI is a kube API client a test can point at a refusing address
// first and at a fake API server later, the way an API server comes back.
type switchableAPI struct {
	mu  sync.Mutex
	api *kubeapi.Client
}

func (s *switchableAPI) set(api *kubeapi.Client) {
	s.mu.Lock()
	s.api = api
	s.mu.Unlock()
}

func (s *switchableAPI) builder() func(string, func(context.Context) (map[int]string, error), func(context.Context) (map[int]string, error), func(context.Context) (map[int][]string, error), *slog.Logger) (*kube.Driver, error) {
	return func(stateDir string, a, b func(context.Context) (map[int]string, error), d func(context.Context) (map[int][]string, error), log *slog.Logger) (*kube.Driver, error) {
		s.mu.Lock()
		api := s.api
		s.mu.Unlock()
		return kubeBuilder(api)(stateDir, a, b, d, log)
	}
}

// answeringKubeAPI is a fake API server with the agent's node, DaemonSet
// and pod, so Detect succeeds.
func answeringKubeAPI(t *testing.T) *kubeapi.Client {
	t.Helper()
	srv := kubefake.New(t, "gpuworks-system", "node-1")
	if err := srv.Client().Create(context.Background(), kubeapi.PodsPath("gpuworks-system"), kubeapi.Pod{
		Metadata: kubeapi.ObjectMeta{Name: "agent-pod", Namespace: "gpuworks-system"},
		Spec:     kubeapi.PodSpec{Containers: []kubeapi.Container{{Name: "agent", Image: "gpuworks/gpuworks-agent:v1"}}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	return srv.Client()
}

// fastForcedRetry makes the wait for a forced runtime fast and its restart
// observable, and returns the channel each restart is announced on.
func fastForcedRetry(t *testing.T) chan struct{} {
	t.Helper()
	restarted := make(chan struct{}, 4)
	previousRestart, previousFirst := forcedRuntimeRestart, forcedRuntimeRetryFirst
	forcedRuntimeRestart = func() error { restarted <- struct{}{}; return nil }
	forcedRuntimeRetryFirst = time.Millisecond
	t.Cleanup(func() { forcedRuntimeRestart, forcedRuntimeRetryFirst = previousRestart, previousFirst })
	t.Setenv(forcedRuntimeRetryEnv, "")
	return restarted
}

// The wait itself: only a node told to run on Kubernetes whose runtime did
// not come up waits for it, through the production pieces (the node built
// from a forced kube driver whose API server first refuses connections and
// then answers, detection as startup runs it, and the restart seam).
func TestAKubeNodeWithoutItsRuntimeRestartsOnceTheAPIServerAnswers(t *testing.T) {
	api := &switchableAPI{api: unreachableAPI(t)}
	useKubeBuilder(t, api.builder())
	n := newForcedNode(t, kube.DriverName)
	if _, blocked := n.RuntimeGPU(context.Background()); blocked != proto.RuntimeUnavailableUnreachable {
		t.Fatalf("blocked = %q", blocked)
	}
	restarted := fastForcedRetry(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if !n.runtimeCtl.choice.watchForced(ctx, n.log, kube.DriverName, n.stateDir, &gpu.SMIProber{}) {
		t.Fatal("no wait started for a kube node without its runtime")
	}
	select {
	case <-restarted:
		t.Fatal("restarted while the API server refuses connections")
	case <-time.After(50 * time.Millisecond):
	}
	api.set(answeringKubeAPI(t))
	select {
	case <-restarted:
	case <-time.After(10 * time.Second):
		t.Fatal("no restart once the API server answered")
	}
	select {
	case <-restarted:
		t.Fatal("restarted twice for one answer")
	case <-time.After(50 * time.Millisecond):
	}

	none := newForcedNode(t, "none")
	if none.runtimeCtl.choice.watchForced(ctx, none.log, "none", none.stateDir, &gpu.SMIProber{}) {
		t.Fatal("a --driver=none node waits for a runtime")
	}
	withEngine := newNodeRuntime(slog.New(slog.DiscardHandler), runtime.Driver(recording.New(filepath.Join(t.TempDir(), "rec.jsonl"))),
		filepath.Join(t.TempDir(), "models"), kube.DriverName, &gpu.SMIProber{}, nil)
	if withEngine.runtimeCtl.choice.watchForced(ctx, withEngine.log, kube.DriverName, withEngine.stateDir, &gpu.SMIProber{}) {
		t.Fatal("a node with a runtime waits for one")
	}
}

// Agent.Run is what starts the wait: an agent run with --driver=kube whose
// API server refuses connections restarts once the API server answers.
func TestRunWaitsForTheForcedKubeRuntime(t *testing.T) {
	api := &switchableAPI{api: unreachableAPI(t)}
	useKubeBuilder(t, api.builder())
	restarted := fastForcedRetry(t)
	t.Setenv("GPUWORKS_SLURM", "off")
	ctx, cancel := context.WithCancel(context.Background())
	a := newTestAgent(t, Config{ServerURL: "http://127.0.0.1:1", Token: "node-token", ForceDriver: kube.DriverName,
		ConnectMode: "server_dial", ListenAddr: "127.0.0.1:0", Prober: metricsOnlyProber{}})
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("Run did not stop")
		}
	}()
	select {
	case <-restarted:
		t.Fatal("restarted while the API server refuses connections")
	case <-time.After(100 * time.Millisecond):
	}
	api.set(answeringKubeAPI(t))
	select {
	case <-restarted:
	case <-time.After(10 * time.Second):
		t.Fatal("Run started no wait for the forced kube runtime")
	}
}

// The startup detection is bounded: an API server that accepts connections
// and never answers is reported unreachable within one attempt's time, so
// the agent still goes on to connect to the server and say so.
func TestStartupKubeDetectionIsTimeBound(t *testing.T) {
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(hang.Close)
	useKubeBuilder(t, kubeBuilder(kubeapi.New(hang.URL, func() (string, error) { return "sa-token", nil }, hang.Client())))
	previous := forcedRuntimeAttemptTimeout
	forcedRuntimeAttemptTimeout = 100 * time.Millisecond
	t.Cleanup(func() { forcedRuntimeAttemptTimeout = previous })
	started := time.Now()
	n := newForcedNode(t, kube.DriverName)
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("startup detection took %v", took)
	}
	if _, blocked := n.RuntimeGPU(context.Background()); blocked != proto.RuntimeUnavailableUnreachable {
		t.Fatalf("blocked = %q, want %q", blocked, proto.RuntimeUnavailableUnreachable)
	}
}

// An API server whose certificate the pod does not trust answers nothing
// the agent can use, and waiting does not change that: setup failed, not
// unreachable.
func TestAnUntrustedAPIServerIsASetupFailure(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(tlsSrv.Close)
	useKubeBuilder(t, kubeBuilder(kubeapi.New(tlsSrv.URL, func() (string, error) { return "sa-token", nil }, &http.Client{})))
	n := newForcedNode(t, kube.DriverName)
	if _, blocked := n.RuntimeGPU(context.Background()); blocked != proto.RuntimeUnavailableSetupFailed {
		t.Fatalf("blocked = %q, want %q", blocked, proto.RuntimeUnavailableSetupFailed)
	}
}
