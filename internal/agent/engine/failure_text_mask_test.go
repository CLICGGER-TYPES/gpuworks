package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/engines"
	"gpuworks.ai/gpuworks/internal/proto"
)

// The exception text of the callable wrapper is the instance's own output. A
// token pasted with a line end is quoted by the HTTP client that refuses it.
func TestACallableFailureMasksTheLaunchsValues(t *testing.T) {
	const token = "loader-value-1"
	for name, reason := range map[string]string{
		"quoted":           `ValueError: Illegal header value b'Bearer ` + token + `\n'`,
		"cut at its bound": strings.Repeat("x", 1018) + " " + token,
	} {
		t.Run(name, func(t *testing.T) {
			body, err := json.Marshal(map[string]string{"status": "failed", "error": reason})
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Server", "GPUWorksCallable/1 Python/3.10.12")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write(body)
			}))
			defer server.Close()
			driver := newLivenessDriver()
			e, log := newLivenessEngine(t, driver)
			spec := runningSpec("callable-mask", serverPort(t, server))
			spec.Engine = engines.Callable
			spec.Env = map[string]string{"HF_TOKEN": token + "\n"}
			id, err := driver.Run(t.Context(), runtime.WorkloadSpec{Name: containerName(spec.UUID)})
			if err != nil {
				t.Fatal(err)
			}
			if e.probeAndReport(t.Context(), spec, id) {
				t.Fatal("failed loader reported ready")
			}
			requireMaskedReport(t, log.snapshot(), token[:5], proto.ErrorCallableInitFailed)
		})
	}
}

// requireMaskedReport wants one failure with code whose text holds a masked
// value and no trace of secret.
func requireMaskedReport(t *testing.T, statuses []proto.InstanceStatus, secret, code string) {
	t.Helper()
	st := failedReport(t, statuses)
	if st.RuntimeFailure.Code != code {
		t.Fatalf("code %s, want %s", st.RuntimeFailure.Code, code)
	}
	if !strings.Contains(st.Message, "<reda") || strings.Contains(st.Message, secret) || strings.Contains(st.RuntimeFailure.Detail, secret) {
		t.Fatalf("reported %q, detail %q", st.Message, st.RuntimeFailure.Detail)
	}
}

// The engine's answer to a sleep order is masked before it is cut to length.
func TestASleepAnswerMasksTheLaunchsValues(t *testing.T) {
	spec := proto.InstanceDesiredState{ResolvedLaunch: proto.ResolvedLaunch{Argv: []string{"serve", "--api-key", "sleeping-value-1"}}}
	pad := strings.Repeat("x", 280)
	for _, body := range []string{
		"worker refused sleeping-value-1",
		`{"detail":"worker refused sleeping-value-1"}`,
		`{"error":{"message":"Traceback (most recent call last):\nRuntimeError: ` + pad + ` sleeping-value-1"}}`,
	} {
		detail, cause := sleepResponseCause(strings.NewReader(body), newLogMask(spec))
		if cause != nil || detail == "" || strings.Contains(detail, "sleep") {
			t.Errorf("%s: detail %q, cause %+v", body, detail, cause)
		}
	}
}

type quotingRunDriver struct {
	imageToleranceDriver
	command string
}

func (d *quotingRunDriver) Run(context.Context, runtime.WorkloadSpec) (string, error) {
	return "", fmt.Errorf("exec: %q: executable file not found in $PATH", d.command)
}

// A command typed as one word is quoted by the runtime that cannot start it.
func TestAFailedRunMasksTheLaunchsValues(t *testing.T) {
	const command = "vllm serve /model --api-key running-value-1"
	var statuses []proto.InstanceStatus
	driver := &quotingRunDriver{imageToleranceDriver: imageToleranceDriver{exists: []bool{true}}, command: command}
	e := NewWithProber(driver, func(st proto.InstanceStatus) { statuses = append(statuses, st) }, slog.Default(), t.TempDir(), injectionProber{})
	h := newSleepHTTPServer(t)
	e.startOrAdopt(t.Context(), proto.InstanceDesiredState{
		UUID: "run-mask", Image: "repo:v1", ResolvedLaunch: proto.ResolvedLaunch{Entrypoint: []string{command}},
		APIPort: h.port(t), Ports: []int{h.port(t)}, StartTimeout: 1,
	})
	requireMaskedReport(t, statuses, "running-value", proto.ErrorContainerRunFailed)
}
