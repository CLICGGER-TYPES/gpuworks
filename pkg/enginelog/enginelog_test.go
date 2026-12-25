package enginelog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const realVLLMLog = `INFO 08-18 10:00:01 [config.py:123] Initializing vllm engine
(EngineCore_0 pid=4123) INFO 08-18 10:00:12 [model_runner.py:1024] Model loading took 14.9889 GiB and 4.32 seconds
(EngineCore_0 pid=4123) INFO 08-18 10:00:20 [worker.py:210] the model weights take 14.99 GiB; non_torch_memory takes 0.30 GiB; PyTorch activation peak memory takes 1.20 GiB; the rest of the memory reserved for KV Cache is 60.20 GiB.
(EngineCore_0 pid=4123) INFO 08-18 10:00:21 [gpu_worker.py:88] Available KV cache memory: 60.20 GiB
INFO 08-18 10:00:22 [executor.py:55] GPU KV cache size: 1,234,567 tokens
INFO 08-18 10:00:22 [executor.py:56] Maximum concurrency for 32768 tokens per request: 12.34x
INFO 08-18 10:00:23 [cache_engine.py:77] # GPU blocks: 27000, # CPU blocks: 4096
(EngineCore_0 pid=4123) INFO 08-18 10:00:35 [model_runner.py:1600] Graph capturing finished in 12 secs, took 0.58 GiB`

func TestParseVLLMDialect(t *testing.T) {
	m := ParseDialect("vllm", realVLLMLog)
	if !m.Found {
		t.Fatal("Found = false, want true")
	}
	if m.ModelWeightsGiB != 14.9889 {
		t.Errorf("ModelWeightsGiB = %v, want 14.9889", m.ModelWeightsGiB)
	}
	if m.KVCacheGiB != 60.20 {
		t.Errorf("KVCacheGiB = %v, want 60.20", m.KVCacheGiB)
	}
	if m.KVCacheTokens != 1234567 {
		t.Errorf("KVCacheTokens = %v, want 1234567", m.KVCacheTokens)
	}
	if m.MaxConcurrency != 12.34 {
		t.Errorf("MaxConcurrency = %v, want 12.34", m.MaxConcurrency)
	}
	if m.NumGPUBlocks != 27000 {
		t.Errorf("NumGPUBlocks = %v, want 27000", m.NumGPUBlocks)
	}
	if m.GraphCaptureGiB != 0.58 {
		t.Errorf("GraphCaptureGiB = %v, want 0.58", m.GraphCaptureGiB)
	}
}

func TestParseUnknownDialectFallsBackToVLLM(t *testing.T) {
	m := ParseDialect("unknown", `Model loading took 8.5 GiB and 2.10 seconds`)
	if !m.Found || m.ModelWeightsGiB != 8.5 {
		t.Fatalf("unexpected result: %+v", m)
	}
}

func TestParseEmptyAndGarbage(t *testing.T) {
	for _, in := range []string{"", "   \n\t", "nothing to see here\nrandom log line 42\n"} {
		m := Parse(in)
		if m.Found {
			t.Errorf("Parse(%q).Found = true, want false", in)
		}
		if m != (Measured{}) {
			t.Errorf("Parse(%q) = %+v, want zero", in, m)
		}
	}
}

// The line a failed engine's output ends with is its last error, found among
// the final lines and stripped of colour codes; an ordinary last line says
// nothing about the failure and gives none.
func TestLastErrorIsTheFinalErrorLine(t *testing.T) {
	long := strings.Repeat("x", 400)
	for name, tc := range map[string]struct{ logs, want string }{
		"python exception":   {"Traceback (most recent call last):\n  File \"x\", line 1\n\x1b[31mRuntimeError: Failed to infer device type\x1b[0m\n\n", "RuntimeError: Failed to infer device type"},
		"argparse":           {"usage: vllm\nvllm: error: unrecognized arguments: --x\n", "vllm: error: unrecognized arguments: --x"},
		"prefixed exception": {"(EngineCore pid=1) torch.OutOfMemoryError: CUDA out of memory\nINFO shutting down\n", "(EngineCore pid=1) torch.OutOfMemoryError: CUDA out of memory"},
		"ordinary last line": {"INFO serving\nINFO 200 GET /health\n", ""},
		"nothing":            {"", ""},
		"bounded":            {"ValueError: " + long, "ValueError: " + long[:288] + "…"},
	} {
		if got := LastError(tc.logs); got != tc.want {
			t.Errorf("%s: LastError = %q, want %q", name, got, tc.want)
		}
	}
	// Only the final lines are searched: an error long before the end is history.
	if got := LastError("ValueError: early\n" + strings.Repeat("INFO line\n", 60)); got != "" {
		t.Errorf("an error before the final lines = %q", got)
	}
}

// vLLM ends a failed start with the API server's "Engine core
// initialization failed. See root cause above." The cause is a worker's or
// the engine core's exception further up, each rank repeating it. Both
// fixtures are this repository's 8 × B300 Kimi-K3.1-Pro failures; the worker
// tracebacks of the first are verbatim, the wrapper tail after them is the
// shape vLLM prints.
func TestRootCauseLooksPastVLLMWrapperExceptions(t *testing.T) {
	for _, tc := range []struct{ file, want string }{
		{"vllm-max-num-seqs-failure.txt", "ValueError: max_num_seqs (1024) exceeds available Mamba cache blocks (839). Each decode sequence requires one Mamba cache block"},
		{"vllm-kv-cache-failure.txt", "ValueError: To serve at least one request with the models's max seq len (1048576), (16.92 GiB KV cache is needed, which is larger than the available KV cache memory (14.21 GiB)."},
	} {
		raw, err := os.ReadFile(filepath.Join("testdata", tc.file))
		if err != nil {
			t.Fatal(err)
		}
		if last := LastError(string(raw)); !strings.Contains(last, "See root cause above") {
			t.Fatalf("%s: fixture no longer ends on the wrapper: %q", tc.file, last)
		}
		got := RootCause(string(raw))
		if !strings.HasPrefix(got, tc.want) || len([]rune(got)) > lastErrorMax+1 {
			t.Errorf("%s: RootCause = %q, want it to start %q", tc.file, got, tc.want)
		}
	}
}

func TestRootCauseKeepsTheFinalErrorUnlessItIsAWrapper(t *testing.T) {
	const pointer = "(APIServer pid=1) ERROR 12-01 16:17:27 [async_llm.py:906] vllm.v1.engine.exceptions.EngineDeadError: EngineCore encountered an issue. See stack trace (above) for the root cause."
	const offload = "(EngineCore pid=107) ERROR 12-01 16:17:27 [core.py:1750] RuntimeError: offload failed"

	for name, tc := range map[string]struct{ logs, want string }{
		"engine death points to an earlier exception": {offload + "\n" + pointer, "RuntimeError: offload failed"},
		"engine death has no earlier exception":       {pointer, pointer},
		// An exception handled long before the end is not the cause of an
		// argparse failure.
		"final error is not a wrapper": {"ValueError: handled during load\nusage: vllm\nvllm: error: unrecognized arguments: --x\n", "vllm: error: unrecognized arguments: --x"},
		"only wrappers":                {"RuntimeError: Engine core initialization failed. See root cause above.\n", "RuntimeError: Engine core initialization failed. See root cause above."},
		"dotted exception under tag":   {"(Worker_TP0 pid=9) ERROR 11-05 13:00:00 [w.py:1] torch.OutOfMemoryError: CUDA out of memory. Tried to allocate 2.00 GiB\n(APIServer pid=1) RuntimeError: Engine core initialization failed. See root cause above. Failed core proc(s): {}\n", "torch.OutOfMemoryError: CUDA out of memory. Tried to allocate 2.00 GiB"},
		// The server's line is GWKS-505's, as the failed instance reported it;
		// the scheduler's exception above it is the shape SGLang prints.
		"sglang child failed at launch":  {"[2026-11-24 18:07:29 TP0] Scheduler hit an exception: Traceback (most recent call last):\n  File \"scheduler.py\", line 1, in run\nRuntimeError: CUDA error: out of memory\n\n[2026-11-24 18:07:31 1] ERROR Received sigquit from a child process. It usually means the child failed.\n", "RuntimeError: CUDA error: out of memory"},
		"sglang child left no exception": {"[2026-11-24 18:07:31 1] ERROR Received sigquit from a child process. It usually means the child failed.\n", "[2026-11-24 18:07:31 1] ERROR Received sigquit from a child process. It usually means the child failed."},
		"nothing":                        {"INFO serving\n", ""},
	} {
		if got := RootCause(tc.logs); got != tc.want {
			t.Errorf("%s: RootCause = %q, want %q", name, got, tc.want)
		}
	}
}

func TestPrewarmSleepCause(t *testing.T) {
	const core = "(EngineCore pid=107) ERROR 12-01 16:24:56 [core.py:1750] "
	const start = core + "Invocation of sleep method failed\n"
	const access = `INFO: 127.0.0.1:43770 - "POST /sleep?level=1 HTTP/1.1" 500 Internal Server Error`
	const oom = core + "torch.OutOfMemoryError: allocate_host_memory_slowpath: aclrtMallocHostWithCfg, error code is 207001\n"
	const native = core + "[PID: 107] 2026-12-01-16:24:56 Resource_Error_Insufficient_Host_Memory(EL0018): Failed to allocate 67108864 bytes host memory requested by the RUNTIME module.\n"
	const outer = "\nException in ASGI application\nvllm.v1.engine.exceptions.EngineDeadError: See stack trace above for the root cause"
	const other = core + "RuntimeError: sleep is disabled\n"
	const health = `INFO: 127.0.0.1:43770 - "GET /health HTTP/1.1" 200 OK` + "\n"
	for _, tc := range []struct {
		name, log, want string
	}{
		{"Ascend host allocation from GWKS-626", start + oom + native + access + outer, "failed to allocate 64 MiB of pinned host memory (EL0018)"},
		{"size belongs to this attempt", start + oom + strings.Replace(native, "67108864", "33554432", 1) + access, "failed to allocate 32 MiB of pinned host memory (EL0018)"},
		{"different engine exception", start + other + access + outer, "RuntimeError: sleep is disabled"},
		{"ordinary Python exception", start + core + "Exception: offload unavailable\n" + access, "Exception: offload unavailable"},
		{"metrics scrape after access", start + other + access + "\n" + strings.Replace(health, "/health", "/metrics", 1), "RuntimeError: sleep is disabled"},
		{"other process interleaved", start + other + strings.Replace(oom, "pid=107", "pid=3", 1) + access, "RuntimeError: sleep is disabled"},
		{"unrelated method alone supplies no evidence", start + core + "Invocation of profile method failed\n" + oom + native + access, ""},
		{"access emitted first", access + "\n" + start + oom + native, "failed to allocate 64 MiB of pinned host memory (EL0018)"},
		{"access interleaved with traceback", start + oom + access + "\n" + native, "failed to allocate 64 MiB of pinned host memory (EL0018)"},
		{"native allocation message first", start + native + oom + access, "failed to allocate 64 MiB of pinned host memory (EL0018)"},
		{"indented exception line", start + core + "  RuntimeError: sleep is disabled\n" + access, "RuntimeError: sleep is disabled"},
		{"other logger from same process has the only exception", start + strings.Replace(other, "core.py:1750", "other.py:42", 1) + access, ""},
		{"overlapping failed sleep requests", start + other + start + oom + native + access + "\n" + access, ""},
		{"unpaired sleep exceptions", start + other + start + oom + native + access, ""},
		{"new failure after previous sleep", start + oom + native + access + "\n" + start + other + access, "RuntimeError: sleep is disabled"},
		{"previous request", start + oom + native + access + "\n" + health + access, ""},
		{"old startup exception", oom + native + access, ""},
		{"no access record", start + oom + native, ""},
		{"later unrelated operation", start + other + core + "Invocation of profile method failed\n" + oom + native + access, "RuntimeError: sleep is disabled"},
		{"wake response", start + other + strings.Replace(access, "/sleep?level=1", "/wake_up", 1), ""},
		{"manual sleep", start + other + strings.Replace(access, "level=1", "level=1&mode=wait", 1), ""},
		{"successful sleep", start + other + strings.Replace(access, "500 Internal Server Error", "200 OK", 1), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, cause := SleepFailureCause(tc.log, "/sleep?level=1", 500)
			if cause != nil {
				got = cause.Fallback()
			}
			if got != tc.want {
				t.Errorf("cause = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPrewarmSleepCauseIgnoresUnrelatedOutput(t *testing.T) {
	const core = "(EngineCore pid=107) ERROR 12-01 16:24:56 [core.py:1750] "
	trace := []string{
		core + "Invocation of sleep method failed",
		core + "torch.OutOfMemoryError: aclrtMallocHostWithCfg, error code is 207001",
		core + "Resource_Error_Insufficient_Host_Memory(EL0018): Failed to allocate 67108864 bytes host memory requested by the RUNTIME module.",
		`INFO: client - "POST /sleep?level=1 HTTP/1.1" 500 Internal Server Error`,
	}
	for _, noise := range []string{
		`INFO: client - "GET /metrics2 HTTP/1.1" 200 OK`,
		`INFO: client - "GET /health HTTP/1.1" 200 OK`,
		`INFO: client - "POST /v1/completions HTTP/1.1" 500 Internal Server Error`,
		"(EngineCore pid=107) ERROR 12-01 16:24:56 [other.py:42] RuntimeError: unrelated operation",
		"(Worker pid=5) ERROR 12-01 16:24:56 [core.py:1750] Invocation of profile method failed",
	} {
		for at := 0; at <= len(trace); at++ {
			lines := append([]string{}, trace[:at]...)
			lines = append(lines, noise)
			lines = append(lines, trace[at:]...)
			detail, cause := SleepFailureCause(strings.Join(lines, "\n"), "/sleep?level=1", 500)
			if detail != "" || cause == nil || cause.Code != CodePinnedHostAllocationFailed || cause.NeededBytes != 64<<20 || cause.NativeCode != "EL0018" {
				t.Errorf("insert %q at %d: detail %q, cause %+v", noise, at, detail, cause)
			}
		}
	}
}

func TestPrewarmSleepCauseWithoutSource(t *testing.T) {
	const marker = "Invocation of sleep method failed"
	const current = "RuntimeError: offload failed"
	const other = "ValueError: unrelated background task"
	const access = `INFO: client - "POST /sleep?level=1 HTTP/1.1" 500`
	for _, tc := range []struct {
		name  string
		lines []string
		want  string
	}{
		{"single exception", []string{marker, current, access}, current},
		{"background before invocation", []string{other, marker, current, access}, current},
		{"background inside invocation", []string{marker, other, current, access}, ""},
		{"background after exception", []string{marker, current, other, access}, ""},
		{"background after access", []string{marker, current, access, other}, ""},
		{"access first and ambiguous exceptions", []string{access, marker, other, current}, ""},
		{"unrelated access between records", []string{marker, `"GET /metrics2 HTTP/1.1" 200`, current, access}, current},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, cause := SleepFailureCause(strings.Join(tc.lines, "\n"), "/sleep?level=1", 500)
			if got != tc.want || cause != nil {
				t.Fatalf("got detail %q, cause %+v; want detail %q", got, cause, tc.want)
			}
		})
	}
}

func TestPythonShutdownDoesNotHideStartupMemoryError(t *testing.T) {
	const root = "ValueError: Free memory on device cuda:0 (7.51/96.0 GiB) on startup is less than desired GPU memory utilization (0.9, 86.4 GiB)"
	const shutdown = "ImportError: sys.meta_path is None, Python is likely shutting down"
	if got := RootCause("(EngineCore pid=3) " + root + "\nRuntimeError: Engine core initialization failed. See root cause above.\n" + shutdown); got != root {
		t.Fatalf("root cause = %q", got)
	}
	if got := RootCause(shutdown); got != shutdown {
		t.Fatalf("lone shutdown error = %q", got)
	}
}
