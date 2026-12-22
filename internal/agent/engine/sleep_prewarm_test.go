package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/pkg/enginelog"
)

type prewarmLogDriver struct {
	loggingHeadlessDriver
	logID   string
	removed bool

	openLogs func(context.Context) io.ReadCloser
}

func (d *prewarmLogDriver) Logs(ctx context.Context, id string, follow bool, tail int) (io.ReadCloser, error) {
	d.logID = id
	if d.removed {
		return nil, errors.New("container already removed")
	}
	if _, ok := ctx.Deadline(); !ok {
		return nil, errors.New("unbounded diagnostic read")
	}
	if d.openLogs != nil {
		return d.openLogs(ctx), nil
	}
	return d.loggingHeadlessDriver.Logs(ctx, id, follow, tail)
}

func (d *prewarmLogDriver) Remove(context.Context, string) error {
	d.removed = true
	return nil
}

// The fixture contains verbatim excerpts from a TP=1 Ascend prewarm failure:
// the EngineCore traceback, the HTTP access record and the API server wrapper.
func prewarmFailureLog(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("testdata/vllm_ascend_tp1_sleep_failure.txt")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestProbeAndReportPrewarmFailureReportsFailed(t *testing.T) {
	logs := prewarmFailureLog(t)
	const wrapper = "EngineCore encountered an issue. See stack trace (above) for the root cause."
	// Verbatim vLLM 0.32 response from a two-GPU run with a sleep error injected on rank 1.
	const tp2Response = `{"error":{"message":"Call to sleep method failed: Worker failed with error 'YAONING_TP2_RANK1_SLEEP_FAILURE', please check the stack trace above for the root cause","type":"InternalServerError","param":null,"code":500}}`
	const workerError = "YAONING_TP2_RANK1_SLEEP_FAILURE"
	const hostOOM = "failed to allocate 64 MiB of pinned host memory (EL0018)"
	// Combine the observed TP=2 response envelope with the two Ascend allocation
	// diagnostics. The worker may serialize str(e) without the Python class.
	const allocator = "allocate_host_memory_slowpath: NPU function error: aclrtMallocHostWithCfg, error code is 207001"
	const torchOOM = "torch.OutOfMemoryError: " + allocator
	const allocation = "Resource_Error_Insufficient_Host_Memory(EL0018): Failed to allocate 67108864 bytes host memory"
	for _, tc := range []struct {
		name, path, response, logs, reason string
		status                             int
		logErr                             error
		wantLogs                           bool
	}{
		{name: "FastAPI detail wins over logs", response: `{"detail":"sleep is disabled"}`, logs: logs, reason: "sleep is disabled"},
		{name: "vLLM error message", response: `{"error":{"message":"offload worker failed"}}`, reason: "offload worker failed"},
		{name: "TP2 worker error from response", response: tp2Response, logs: "ValueError: YAONING_TP2_UNRELATED_BACKGROUND_ERROR", reason: workerError},
		{name: "worker response carries Ascend allocation", response: strings.Replace(tp2Response, workerError, torchOOM+`\n`+allocation, 1), reason: hostOOM},
		{name: "worker exception without class", response: strings.Replace(tp2Response, workerError, allocator+`\n`+allocation, 1), reason: hostOOM},
		{name: "plain response carries Ascend allocation", response: torchOOM + "\n" + allocation, reason: hostOOM},
		{name: "single line allocation", response: torchOOM + "; " + allocation, reason: hostOOM},
		{name: "only allocator error code", response: strings.Replace(tp2Response, workerError, torchOOM, 1), logs: logs, reason: torchOOM},
		{name: "only native allocation", response: allocation, logs: logs, reason: allocation},
		{name: "conflicting requested sizes", response: torchOOM + "\n" + allocation + "\n" + strings.Replace(allocation, "67108864", "33554432", 1), logs: logs, reason: torchOOM},
		{name: "allocation belongs to a different worker", response: torchOOM + "\n(Worker_TP0 pid=17) " + allocation, logs: logs, reason: torchOOM},
		{name: "separate exceptions in response", response: torchOOM + "\nRuntimeError: other operation failed\n" + allocation, logs: logs, reason: "RuntimeError: other operation failed"},
		{name: "worker error with credentials and quotes", response: strings.Replace(tp2Response, workerError, "couldn't offload: API_TOKEN=private-value", 1), reason: "couldn't offload: API_TOKEN=<redacted>"},
		{name: "worker traceback in response", response: strings.Replace(tp2Response, workerError, `Traceback (most recent call last):\nRuntimeError: offload failed`, 1), reason: "RuntimeError: offload failed"},
		{name: "worker only points to stack trace", response: strings.Replace(tp2Response, workerError, wrapper, 1), logs: logs, reason: hostOOM, wantLogs: true},
		{name: "worker returned a generic 500", response: strings.Replace(tp2Response, workerError, "Internal Server Error", 1), logs: logs, reason: hostOOM, wantLogs: true},
		{name: "worker returned an HTML error page", response: strings.Replace(tp2Response, workerError, "<html>Internal Server Error</html>", 1), logs: logs, reason: hostOOM, wantLogs: true},
		{name: "empty worker error", response: strings.Replace(tp2Response, workerError, "", 1), logs: logs, reason: hostOOM, wantLogs: true},
		{name: "generic detail with specific error", response: `{"detail":"Internal Server Error","error":{"message":"offload worker failed"}}`, reason: "offload worker failed"},
		{name: "multiline exception in response", response: `{"detail":"Traceback (most recent call last):\nRuntimeError: offload worker failed"}`, reason: "RuntimeError: offload worker failed"},
		{name: "plain engine response", response: "worker timed out", reason: "worker timed out"},
		{name: "redacted response", response: "API_TOKEN=private-value", reason: "API_TOKEN=<redacted>"},
		{name: "wrapper in error message uses logs", response: `{"error":{"message":"` + wrapper + `"}}`, logs: logs, reason: hostOOM, wantLogs: true},
		{name: "bare wrapper without diagnostics", response: wrapper, wantLogs: true},
		{name: "plain pointer uses logs", response: "See stack trace above for the root cause.", logs: logs, reason: hostOOM, wantLogs: true},
		{name: "concrete reason with traceback hint", response: "worker ran out of memory. See stack trace (above) for the root cause.", logs: logs, reason: "worker ran out of memory. See stack trace (above) for the root cause."},
		{name: "specific detail after wrapper", response: `{"detail":"` + wrapper + `","message":"worker refused offload"}`, logs: logs, reason: "worker refused offload"},
		{name: "concrete traceback under wrapper", response: "RuntimeError: offload worker failed\nvllm.v1.engine.exceptions.EngineDeadError: " + wrapper, logs: logs, reason: "RuntimeError: offload worker failed"},
		{name: "generic response uses incident evidence", response: "Internal Server Error", logs: logs, reason: hostOOM, wantLogs: true},
		{name: "concurrent access around the sleep traceback", response: "Internal Server Error", logs: strings.Replace(logs, "\nINFO:", "\n"+`INFO: client - "POST /other HTTP/1.1" 500`+"\nINFO:", 1) + `INFO: client - "GET /metrics2 HTTP/1.1" 200`, reason: hostOOM, wantLogs: true},
		{name: "empty response", logs: logs, reason: hostOOM, wantLogs: true},
		{name: "HTTP status only", response: "HTTP 500", logs: logs, reason: hostOOM, wantLogs: true},
		{name: "HTML error page", response: "<html>Internal Server Error</html>", logs: logs, reason: hostOOM, wantLogs: true},
		{name: "oversized response", response: strings.Repeat("x", 16<<10), logs: logs, reason: hostOOM, wantLogs: true},
		{name: "no diagnostic", response: `{"detail":"Internal Server Error"}`, wantLogs: true},
		{name: "log read timed out", logErr: context.DeadlineExceeded, wantLogs: true},
		{name: "secret in log detail", logs: "Invocation of sleep method failed\nRuntimeError: bad API_TOKEN=private-value\n" + `INFO: 127.0.0.1:43770 - "POST /sleep?level=1 HTTP/1.1" 500`, reason: "RuntimeError: bad API_TOKEN=<redacted>", wantLogs: true},
		{name: "malformed JSON", response: `{"detail":`, logs: logs, reason: hostOOM, wantLogs: true},
		{name: "old startup error", logs: "AttributeError: stale", wantLogs: true},
		{name: "wake failed", path: "/wake_up", response: "wake refused", logs: logs},
		{name: "different status", status: http.StatusServiceUnavailable, response: "unavailable", logs: logs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.path
			if path == "" {
				path = "/sleep"
			}
			code := tc.status
			if code == 0 {
				code = http.StatusInternalServerError
			}
			h := newSleepHTTPServer(t)
			h.status[path], h.body[path] = code, tc.response
			driver := &prewarmLogDriver{loggingHeadlessDriver: loggingHeadlessDriver{
				headlessTestDriver: &headlessTestDriver{status: runtime.Status{Exists: true, Running: true}},
				logs:               tc.logs, logsErr: tc.logErr,
			}}
			var statuses []proto.InstanceStatus
			e := newHermeticEngine(driver, func(st proto.InstanceStatus) { statuses = append(statuses, st) }, slog.Default(), t.TempDir())
			spec := proto.InstanceDesiredState{UUID: "prewarm-fail", Sleepable: true, APIPort: h.port(t), StartTimeout: 1}
			e.probeAndReport(t.Context(), spec, "this-engine")
			failed := failedReport(t, statuses)
			if len(statuses) != 2 || statuses[0].State != proto.InstOptimizing || !driver.removed {
				t.Fatal("prewarm failure should reclaim the container and report failure after optimizing")
			}
			wantURL := h.server.URL + path
			if path == "/sleep" {
				wantURL += "?level=1"
				if slices.Contains(h.calls, "POST /wake_up") {
					t.Fatal("wake attempted after failed sleep")
				}
			}
			detail := fmt.Sprintf("%s: http %d", wantURL, code)
			fallback := detail
			if tc.reason != "" {
				fallback += ": " + tc.reason
			}
			wantCauses := []proto.FailureCause(nil)
			if tc.reason == hostOOM {
				wantCauses = []proto.FailureCause{{Code: enginelog.CodePinnedHostAllocationFailed, NeededBytes: 64 << 20, NativeCode: "EL0018"}}
			} else {
				detail = fallback
			}
			f := failed.RuntimeFailure
			if f.Code != proto.ErrorSleepPrewarmFailed || f.Detail != detail || f.Phase != proto.PhaseHealthCheck || failed.Message != "sleep prewarm failed: "+fallback {
				t.Fatalf("failure = %+v, message = %q, want detail %q", f, failed.Message, detail)
			}
			if !reflect.DeepEqual(f.Causes, wantCauses) {
				t.Fatalf("coded causes = %+v, want %+v", f.Causes, wantCauses)
			}
			if (driver.logID != "") != tc.wantLogs || (tc.wantLogs && driver.logID != "this-engine") {
				t.Errorf("unexpected diagnostic log read for container %q", driver.logID)
			}
		})
	}
}

func TestPrewarmStatusSurvivesStalledResponseBody(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, "unfinished diagnosis")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()

	// Give the request a longer deadline so it can only pass by applying the
	// shorter budget to the response body after receiving the HTTP status.
	ctx, cancel := context.WithTimeout(t.Context(), 3*engineHealthTimeout)
	defer cancel()
	url := server.URL + "/sleep?level=1"
	start := time.Now()
	err := postVLLM(ctx, url, nil, &LogMask{})
	elapsed := time.Since(start)
	var status *engineStatusError
	if !errors.As(err, &status) || status.Error() != url+": http 500" {
		t.Fatalf("stalled response body returned %v", err)
	}
	if ctx.Err() != nil || elapsed < engineHealthTimeout {
		t.Fatalf("body read ended after %v, parent error %v", elapsed, ctx.Err())
	}
}

func TestPrewarmStatusSurvivesInterruptedLogRead(t *testing.T) {
	logs := prewarmFailureLog(t)
	for _, tc := range []struct {
		name   string
		stalls bool
	}{
		{"partial stream fails", false},
		{"partial stream stalls", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				written := make(chan error, 1)
				driver := &prewarmLogDriver{
					loggingHeadlessDriver: loggingHeadlessDriver{headlessTestDriver: &headlessTestDriver{}},
					openLogs: func(ctx context.Context) io.ReadCloser {
						r, w := io.Pipe()
						go func() {
							// This prefix alone would identify a cause if treated as a complete log.
							_, err := io.WriteString(w, logs)
							written <- err
							if tc.stalls {
								<-ctx.Done()
								w.CloseWithError(ctx.Err())
							} else {
								w.CloseWithError(io.ErrUnexpectedEOF)
							}
						}()
						return r
					},
				}
				engine := newHermeticEngine(driver, nil, slog.Default(), t.TempDir())
				status := &engineStatusError{url: "http://127.0.0.1/sleep?level=1", status: http.StatusInternalServerError}
				want := status.Error()
				start := time.Now()
				err := engine.prewarmSleepFailure(t.Context(), proto.InstanceDesiredState{}, "this-engine", "/sleep?level=1", status)
				if err != status || err.Error() != want {
					t.Fatalf("interrupted log read returned %v, want %s", err, want)
				}
				if driver.logID != "this-engine" {
					t.Fatalf("read logs for %q", driver.logID)
				}
				if err := <-written; err != nil {
					t.Fatalf("partial log was not read: %v", err)
				}
				var wantDelay time.Duration
				if tc.stalls {
					wantDelay = engineHealthTimeout
				}
				if elapsed := time.Since(start); elapsed != wantDelay {
					t.Fatalf("log read took %v, want %v", elapsed, wantDelay)
				}
			})
		})
	}
}
