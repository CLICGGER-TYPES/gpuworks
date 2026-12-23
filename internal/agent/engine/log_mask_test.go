package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/pkg/enginelog"
)

func secretSpec(uuid, token string) proto.InstanceDesiredState {
	spec := proto.InstanceDesiredState{UUID: uuid, DesiredState: "running"}
	spec.Env = map[string]string{"HF_TOKEN": token}
	return spec
}

// endedContext lets a test hand the engine desired states without starting
// anything: an attempt under an ended context does nothing.
func endedContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestLogMaskTakesEverySecretOfTheLaunch(t *testing.T) {
	spec := secretSpec("mask-launch", "env-token-value")
	spec.Entrypoint, spec.Argv = []string{"vllm", "serve"}, []string{"--api-key", "argv-key-value"}
	spec.PreStartScript = "export S3_SECRET=script-secret-value"
	spec.DockerArgs = []string{"-e", "DB_PASSWORD=docker-pass-value"}
	spec.EngineAPIKey = "engine-key-value"
	spec.ServedModelName = "served-model"
	spec.Env["ROUTE_TOKEN"] = "served-model"
	line := "env-token-value argv-key-value script-secret-value docker-pass-value engine-key-value served-model"
	if got, want := newLogMask(spec).Line(line), strings.Repeat("<redacted> ", 5)+"served-model"; got != want {
		t.Fatalf("masked %q, want %q", got, want)
	}
}

// The container under a UUID keeps printing the values it was started with
// until it is replaced: a new launch adds to its mask, the next container
// starts a new one, and a reader of the old output keeps the old.
func TestLogMaskLivesAsLongAsItsContainer(t *testing.T) {
	e, _ := newLivenessEngine(t, newLivenessDriver())
	const line = "old-token-value new-token-value"
	e.SetDesiredFull(endedContext(), []proto.InstanceDesiredState{secretSpec("mask-life", "old-token-value")})
	old := e.LogMask("mask-life")
	if got := old.Line(line); got != "<redacted> new-token-value" {
		t.Fatalf("first launch: %q", got)
	}
	next := secretSpec("mask-life", "new-token-value")
	e.ApplyUpdate(endedContext(), []proto.InstanceDesiredState{next}, nil)
	if got := e.LogMask("mask-life"); got != old || got.Line(line) != "<redacted> <redacted>" {
		t.Fatalf("a changed launch: same mask %v, %q", got == old, got.Line(line))
	}
	waitIdle(t, e, "mask-life")
	e.renewLogMask(next)
	if got := e.LogMask("mask-life").Line(line); got != "old-token-value <redacted>" {
		t.Fatalf("the next container: %q", got)
	}
	if got := old.Line(line); got != "<redacted> <redacted>" {
		t.Fatalf("a reader of the old container: %q", got)
	}
	e.ApplyUpdate(endedContext(), nil, []string{"mask-life"})
	if e.LogMask("mask-life") != nil {
		t.Fatal("the mask outlived its instance")
	}
	e.mu.Lock()
	_, kept := e.instances["mask-life"]
	e.mu.Unlock()
	if kept {
		t.Fatal("the instance's record outlived its removal")
	}
}

// Creating a container forgets what earlier ones under the UUID held.
func TestStartingAContainerRenewsItsLogMask(t *testing.T) {
	driver := newLivenessDriver()
	e, log := newLivenessEngine(t, driver)
	port := healthyEngine(t)
	first := runningSpec("mask-renew", port)
	first.Env = map[string]string{"HF_TOKEN": "old-token-value"}
	serve(t, e, log, first)
	waitIdle(t, e, first.UUID)
	stopped := first
	stopped.DesiredState = "stopped"
	stopped.Env = map[string]string{"HF_TOKEN": "new-token-value"}
	e.SetDesiredFull(context.Background(), []proto.InstanceDesiredState{stopped})
	waitIdle(t, e, first.UUID)
	second := first
	second.Env = stopped.Env
	serve(t, e, log, second)
	if got := e.LogMask(first.UUID).Line("old-token-value new-token-value"); got != "old-token-value <redacted>" {
		t.Fatalf("after a restart with new values: %q", got)
	}
}

// The lines a failure quotes leave the node in the status report.
func TestAFailureReportQuotesMaskedLines(t *testing.T) {
	const secret = "engine key value 0001"
	spec := secretSpec("", secret)
	pad := strings.Repeat("x", 270) // the line is cut inside the secret, 300 characters in
	for name, tc := range map[string]struct{ logs, code string }{
		"last lines":        {"starting with " + secret + "\nusage: serve\n", ""},
		"root cause":        {"ValueError: refused key " + secret + "\n", ""},
		"cut at its bound":  {"ValueError: " + pad + secret + "\n", ""},
		"known failure":     {"torch.OutOfMemoryError: CUDA out of memory. Tried to allocate 20.00 MiB for " + secret + "\n", enginelog.CodeCUDAOOM},
		"printed arguments": {"non-default args: {'api_key': ['k1'], 'x': '" + secret + "'}\n", ""},
	} {
		st := exitedWorkerReport(t, tc.logs, spec)
		wire, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(wire), "engine key") || strings.Contains(string(wire), "k1") {
			t.Errorf("%s: %s", name, wire)
		}
		if !strings.Contains(string(wire), "redacted") {
			t.Errorf("%s: the quoted line is gone: %s", name, wire)
		}
		if tc.code != "" && (len(st.RuntimeFailure.Causes) != 1 || st.RuntimeFailure.Causes[0].Code != tc.code) {
			t.Errorf("%s: causes %+v", name, st.RuntimeFailure.Causes)
		}
	}
}
