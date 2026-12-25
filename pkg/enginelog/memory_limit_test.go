package enginelog

import (
	"reflect"
	"testing"
)

// The lines failed instances showed when their dGPU memory limit was too
// small for the engine to start.
const (
	vllmFreeMemoryLine  = "ValueError: Free memory on device cuda:0 (0.75/1.0 GiB) on startup is less than desired GPU memory utilization (0.9, 0.9 GiB). Decrease GPU memory utilization or reduce GPU memory used by other processes."
	vllmKVCacheLine     = "ValueError: To serve at least one request with the models's max seq len (40960), (0.44 GiB KV cache is needed, which is larger than the available KV cache memory (0.09 GiB). Based on the available memory, the estimated maximum model length is 8368."
	torchOOMElidedLine  = "torch.OutOfMemoryError: CUDA out of memory ... GPU 0 has a total capacity of 1024.00 MiB ..."
	torchOOMLine        = "torch.OutOfMemoryError: CUDA out of memory. Tried to allocate 20.00 MiB. GPU 0 has a total capacity of 1024.00 MiB of which 0 bytes is free. Including non-PyTorch memory, this process has 1024.00 MiB memory in use."
	ascendSetDeviceLine = "(EngineCore pid=179) RuntimeError: ExchangeDevice:../torch_npu/csrc/core/npu/sys_ctrl/npu_sys_ctrl.cpp:285 NPU function error: c10_npu::SetDevice(device), error code is 507033"
	ascendMallocLine    = "RuntimeError: malloc:../torch_npu/csrc/core/npu/NPUCachingAllocator.cpp:1335 NPU function error: params.err, error code is 300000"
	flashinferLine      = "Exception: flashinfer_python is installed with version 0.6.8.post1+v0.1.0.ppu2.1.0, which is less than the minimum required version 0.6.12. Please uninstall the old version and reinstall the latest version"
	engineCoreKilled    = "(APIServer pid=1) RuntimeError: Engine core initialization failed. See root cause above. Failed core proc(s): {'EngineCore': -9}"
)

const testGiB = int64(1) << 30

// On an instance with a dGPU memory limit, each way an engine reports
// running out of memory inside it is the limit, with the numbers the line
// gives, and is the only cause reported for it.
func TestMatchWithLimitReadsTheEnginesOwnReport(t *testing.T) {
	cases := []struct {
		name     string
		line     string
		limit    int64
		device   int
		needed   int64
		fallback string
	}{
		// 0.25 GiB already held of the 1.0 GiB the engine sees, 0.9 GiB asked for.
		{"vLLM startup check", vllmFreeMemoryLine, testGiB, 0, 1234803097, "dGPU memory limit reached on GPU 0: the engine needed 1.1 GiB, its limit is 1.0 GiB"},
		{"PyTorch allocator", torchOOMLine, testGiB, 0, testGiB + 20<<20, "dGPU memory limit reached on GPU 0: the engine needed 1.02 GiB, its limit is 1.00 GiB"},
		{"PyTorch allocator, as the ticket quotes it", torchOOMElidedLine, testGiB, 0, 0, "dGPU memory limit reached on GPU 0: the engine could not get the memory it needs within its 1.0 GiB limit"},
		{"PyTorch allocator, older wording", "RuntimeError: CUDA out of memory. Tried to allocate 2.00 GiB (GPU 1; 8.00 GiB total capacity; 7.10 GiB already allocated; 512.00 MiB free; 7.20 GiB reserved in total by PyTorch)", 8 * testGiB, 1, 8*testGiB - 512<<20 + 2*testGiB, "dGPU memory limit reached on GPU 1: the engine needed 9.5 GiB, its limit is 8.0 GiB"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := MatchWithLimit([]string{"INFO start", tc.line}, tc.limit)
			if len(got) != 1 || got[0].Code != CodeDGPUMemoryLimit {
				t.Fatalf("causes = %+v, want %s alone", got, CodeDGPUMemoryLimit)
			}
			c := got[0]
			if c.Device != tc.device || c.NeededBytes != tc.needed || c.LimitBytes != tc.limit {
				t.Fatalf("device %d needed %d limit %d, want %d %d %d", c.Device, c.NeededBytes, c.LimitBytes, tc.device, tc.needed, tc.limit)
			}
			if !reflect.DeepEqual(c.Evidence, []Evidence{{Index: 1, Line: tc.line}}) {
				t.Fatalf("evidence = %+v", c.Evidence)
			}
			if c.Fallback() != tc.fallback {
				t.Fatalf("fallback = %q, want %q", c.Fallback(), tc.fallback)
			}
		})
	}
}

// A KV cache that does not fit an instance with a dGPU memory limit is the
// limit first (the reopened ticket: 1 GiB limit, 0.09 GiB left for 0.44 GiB)
// and the KV cache second. Which fix applies the line cannot say: with a
// generous limit and an oversized context it is the context, so the KV cache
// cause and its advice stay, and no amount is stated for the limit.
func TestAKVCacheThatDoesNotFitALimitedInstanceIsBothCauses(t *testing.T) {
	oversized := "ValueError: To serve at least one request with the models's max seq len (4194304), (120.00 GiB KV cache is needed, which is larger than the available KV cache memory (28.00 GiB). Based on the available memory, the estimated maximum model length is 978000."
	for line, limit := range map[string]int64{vllmKVCacheLine: testGiB, oversized: 40 * testGiB} {
		got := MatchWithLimit([]string{"INFO start", line}, limit)
		if len(got) != 2 || got[0].Code != CodeDGPUMemoryLimit || got[1].Code != CodeKVCacheInsufficient {
			t.Fatalf("%q: causes = %+v, want the limit then the KV cache", line, got)
		}
		if c := got[0]; c.NeededBytes != 0 || c.LimitBytes != limit || c.Device != DeviceUnknown || !reflect.DeepEqual(c.Evidence, []Evidence{{Index: 1, Line: line}}) {
			t.Fatalf("%q: limit cause = %+v", line, c)
		}
	}
	if got, want := MatchWithLimit([]string{vllmKVCacheLine}, testGiB)[0].Fallback(), "dGPU memory limit reached: the engine could not get the memory it needs within its 1.0 GiB limit"; got != want {
		t.Fatalf("fallback = %q, want %q", got, want)
	}
}

// Without a dGPU memory limit the same lines are not a quota problem: a
// whole card PyTorch ran out of is out of GPU memory, and the rest are what
// they were before, unclassified (free memory below the utilization is
// another process holding the card; an Ascend error code is a device's).
func TestTheSameLinesWithoutALimitAreNotTheLimit(t *testing.T) {
	for line, want := range map[string]string{
		vllmFreeMemoryLine:  "",
		vllmKVCacheLine:     CodeKVCacheInsufficient,
		torchOOMLine:        CodeCUDAOOM,
		torchOOMElidedLine:  CodeCUDAOOM,
		ascendMallocLine:    "",
		ascendSetDeviceLine: "",
	} {
		for _, got := range [][]Cause{Match([]string{line}), MatchWithLimit([]string{line}, 0), Classify(line + "\n")} {
			switch {
			case want == "" && len(got) != 0:
				t.Errorf("%q: causes = %+v, want none", line, got)
			case want != "" && (len(got) != 1 || got[0].Code != want):
				t.Errorf("%q: causes = %+v, want %s alone", line, got, want)
			}
		}
	}
}

// A limited instance whose engine saw a device larger than its limit did not
// run out inside the limit: the card's own exhaustion stays what it is.
func TestALimitIsNotBlamedForADeviceItDoesNotSize(t *testing.T) {
	for line, want := range map[string]string{
		"ValueError: Free memory on device cuda:0 (0.75/23.69 GiB) on startup is less than desired GPU memory utilization (0.9, 21.32 GiB). Decrease GPU memory utilization or reduce GPU memory used by other processes.": "",
		"torch.OutOfMemoryError: CUDA out of memory. Tried to allocate 20.00 MiB. GPU 0 has a total capacity of 23.69 GiB of which 3.25 MiB is free.":                                                                      CodeCUDAOOM,
		"RuntimeError: CUDA error: out of memory": CodeCUDAOOM,
		// 20 GiB left for the KV cache is not a device of 1 GiB.
		"ValueError: To serve at least one request with the models's max seq len (1048576), (36.50 GiB KV cache is needed, which is larger than the available KV cache memory (20.00 GiB). Based on the available memory, the estimated maximum model length is 574000.": CodeKVCacheInsufficient,
		// A KV cache shortage that states no amounts cannot be held against the limit.
		"ValueError: The model's max seq len (32768) is larger than the maximum number of tokens that can be stored in KV cache (12000).": CodeKVCacheInsufficient,
	} {
		got := MatchWithLimit([]string{line}, testGiB)
		switch {
		case want == "" && len(got) != 0:
			t.Errorf("%q under a 1 GiB limit: causes = %+v, want none", line, got)
		case want != "" && (len(got) != 1 || got[0].Code != want):
			t.Errorf("%q under a 1 GiB limit: causes = %+v, want %s alone", line, got, want)
		}
	}
}

// The interposer's own refusal is the limit with or without the engine's
// report beside it, and keeps its numbers; a missing glibc still comes first
// and an unrelated cause is kept.
func TestMatchWithLimitKeepsTheTablesOrderAndTheRefusal(t *testing.T) {
	refusal := "[HAMI-core ERROR (pid:9 thread=1 allocator.c:52)]: Device 1 OOM 9663676416 / 8589934592"
	got := MatchWithLimit([]string{refusal, torchOOMLine}, 8*testGiB)
	if len(got) != 2 || got[0].Code != CodeDGPUMemoryLimit || got[0].Device != 1 || got[0].NeededBytes != 9663676416 || got[1].Code != CodeCUDAOOM {
		t.Fatalf("with a refusal: %+v", got)
	}
	got = MatchWithLimit([]string{
		"libc.so.6: version `GLIBC_2.33' not found (required by /opt/libvruntime.so)",
		"OSError: [Errno 98] address already in use",
		torchOOMLine,
		torchOOMLine,
	}, testGiB)
	var codes []string
	for _, c := range got {
		codes = append(codes, c.Code)
	}
	if !reflect.DeepEqual(codes, []string{CodeGLIBCTooOld, CodeDGPUMemoryLimit, CodePortInUse}) {
		t.Fatalf("codes = %v", codes)
	}
	if !reflect.DeepEqual(got[1].Lines(), []string{torchOOMLine, torchOOMLine}) || got[1].Evidence[1].Index != 3 {
		t.Fatalf("limit evidence = %+v", got[1].Evidence)
	}
}

// The Ascend interposer's refusal is the limit by its own numbers, known
// limit or not, and names no device. The allocator error the engine raises
// for it (error code 300000) is not: without the refusal beside it, nothing
// says the limit refused the allocation.
func TestAscendInterposerRefusalIsTheLimit(t *testing.T) {
	lines := []string{
		"(EngineCore pid=179) INFO 11-19 13:42:59 [worker.py:598] Available KV cache memory: 6.38 GiB",
		"[2026-11-19 13:43:04.868] [ERROR] [eNPU] [vCANN_RT] [179:281470230524160:memory_ledger.c:352] Out of memory! Request:312475648 B, accounted:8466202624 B, quota:8589934592 B.",
		"[2026-11-19 13:43:04.868] [ERROR] [eNPU] [vCANN_RT] [179:281470230524160:memory.c:50] Memory reservation rejected for requested:312475648.",
		"(EngineCore pid=179) " + ascendMallocLine,
	}
	for _, limit := range []int64{0, 8 * testGiB} {
		got := MatchWithLimit(lines, limit)
		if len(got) != 1 || got[0].Code != CodeDGPUMemoryLimit {
			t.Fatalf("limit %d: causes = %+v", limit, got)
		}
		c := got[0]
		if c.Device != DeviceUnknown || c.NeededBytes != 8466202624+312475648 || c.LimitBytes != 8589934592 {
			t.Fatalf("limit %d: cause = %+v", limit, c)
		}
		if !reflect.DeepEqual(c.Evidence, []Evidence{{Index: 1, Line: lines[1]}}) {
			t.Fatalf("limit %d: evidence = %+v", limit, c.Evidence)
		}
		if want := "dGPU memory limit reached: requested 298 MiB with 118 MiB available under the 8192 MiB quota (short by 180 MiB)"; c.Fallback() != want {
			t.Fatalf("fallback = %q, want %q", c.Fallback(), want)
		}
	}
	for _, limit := range []int64{0, 8 * testGiB} {
		if got := MatchWithLimit([]string{ascendMallocLine}, limit); len(got) != 0 {
			t.Errorf("allocator error alone, limit %d: causes = %+v, want none", limit, got)
		}
	}
}

func TestAscendQuotaShortfall(t *testing.T) {
	for _, tc := range []struct{ line, want string }{
		{"[vCANN_RT] Out of memory! Request:20971520 B, accounted:4280287232 B, quota:4294967296 B.", "dGPU memory limit reached: requested 20 MiB with 14 MiB available under the 4096 MiB quota (short by 6 MiB)"},
		{"[vCANN_RT] Out of memory! Request:1048576 B, accounted:4294967296 B, quota:4294967296 B.", "dGPU memory limit reached: requested 1 MiB with 0 bytes available under the 4096 MiB quota (short by 1 MiB)"},
		{"[vCANN_RT] Out of memory! Request:1048577 B, accounted:16105078784 B, quota:16106127360 B.", "dGPU memory limit reached: requested 1048577 bytes with 1 MiB available under the 15360 MiB quota (short by 1 byte)"},
	} {
		got := Match([]string{tc.line})
		if len(got) != 1 {
			t.Fatalf("line %q: causes = %v", tc.line, got)
		}
		if msg := got[0].Fallback(); msg != tc.want {
			t.Errorf("line %q: got %q, want %q", tc.line, msg, tc.want)
		}
	}
}

func TestAscendQuotaNeedsEvidenceOfAnOverrun(t *testing.T) {
	const refusal = "[vCANN_RT] Out of memory! Request:20971520 B, accounted:4280287232 B, quota:4294967296 B."
	for _, line := range []string{
		"[vCANN_RT] Out of memory! Request:14680064 B, accounted:4280287232 B, quota:4294967296 B.",
		"[vCANN_RT] Out of memory! Request:1048576 B, accounted:4280287232 B, quota:4294967296 B.",
		"[vCANN_RT] Out of memory! Request:9223372036854775808 B, accounted:0 B, quota:4294967296 B.",
		"[vCANN_RT] Out of memory! Request:9223372036854775807 B, accounted:1 B, quota:4294967296 B.",
	} {
		if got := MatchWithLimit([]string{line, ascendMallocLine}, 4*testGiB); len(got) != 0 {
			t.Errorf("unproven dGPU shortfall for %q: %+v", line, got)
		}
		got := Match([]string{refusal, line})
		if len(got) != 1 || got[0].RequestedBytes != 20971520 || !reflect.DeepEqual(got[0].Lines(), []string{refusal}) {
			t.Errorf("invalid ledger entry hid a valid refusal: %+v", got)
		}
	}
}

func TestLegacyQuotaShortfallBelowGiBPrecision(t *testing.T) {
	const limit = 15 * testGiB
	c := Cause{Code: CodeDGPUMemoryLimit, Device: DeviceUnknown, LimitBytes: limit, NeededBytes: limit + 1}
	if msg := c.Fallback(); msg != "dGPU memory limit reached: the 15.00 GiB limit was exceeded by 1 byte" {
		t.Fatalf("legacy report without the requested allocation: %q", msg)
	}
}

// An Ascend device that would not set up (507033) is not the limit, even on
// an instance that has one: the output of the 1 GiB instance that showed it
// says the die had run out of streams, and a process without a limit met the
// same error on that die. No code names that, so nothing is reported.
func TestAscendStreamExhaustionUnderALimitIsNotTheLimit(t *testing.T) {
	lines := []string{
		"[2026-11-19 11:38:39.750] [ERROR] [eNPU] [vCANN_RT] [179:281453904523520:device.c:59] Call rtSetDevice fails, ret:507033.",
		"(EngineCore pid=179)         rtSetDevice execution failed, reason=device retain error[FUNC:FuncErrorReason][FILE:error_message_manage.cc][LINE:69]",
		"(EngineCore pid=179) [PID: 179] 2026-11-19-11:38:38.325.811 Resource_Error(EE1023): Alloc Stream resource failed. Reason: Too many streams are created.",
		ascendSetDeviceLine,
		"(EngineCore pid=179) ERROR 11-19 11:38:43 [core.py:1330] [PID: 179] 2026-11-19-11:38:38.325.811 Resource_Error(EE1023): Alloc Stream resource failed. Reason: Too many streams are created.",
		"(EngineCore pid=179) ERROR 11-19 11:38:43 [core.py:1330] RuntimeError: ExchangeDevice:../torch_npu/csrc/core/npu/sys_ctrl/npu_sys_ctrl.cpp:285 NPU function error: c10_npu::SetDevice(device), error code is 507033",
	}
	for _, limit := range []int64{0, testGiB} {
		if got := MatchWithLimit(lines, limit); len(got) != 0 {
			t.Errorf("limit %d: causes = %+v, want none", limit, got)
		}
	}
	for i, line := range lines {
		if got := MatchWithLimit([]string{line}, testGiB); len(got) != 0 {
			t.Errorf("line %d alone: causes = %+v, want none", i, got)
		}
	}
}

// ClassifyWithLimit reads a stopped container's whole output like Classify:
// colour codes do not hide the line and an empty output is its own cause.
func TestClassifyWithLimitReadsAStoppedContainersOutput(t *testing.T) {
	got := ClassifyWithLimit("INFO start\n\x1b[31m"+vllmFreeMemoryLine+"\x1b[0m\n", testGiB)
	if len(got) != 1 || got[0].Code != CodeDGPUMemoryLimit || got[0].Evidence[0].Line != vllmFreeMemoryLine {
		t.Fatalf("causes = %+v", got)
	}
	if got := ClassifyWithLimit("", testGiB); len(got) != 1 || got[0].Code != CodeNoOutput {
		t.Fatalf("empty output = %+v", got)
	}
}

// An image whose dependency is older than the engine needs and an engine
// core killed by a signal are not failures the table names: neither line
// proves a cause it has a code for, with or without a limit.
func TestDependencyMismatchAndKilledCoreStayUnclassified(t *testing.T) {
	for _, line := range []string{flashinferLine, engineCoreKilled} {
		if got := MatchWithLimit([]string{line}, 40*testGiB); len(got) != 0 {
			t.Errorf("%q: causes = %+v, want none", line, got)
		}
	}
	if got := RootCause(flashinferLine + "\n"); got != flashinferLine {
		t.Errorf("root cause = %q, want the dependency error itself", got)
	}
}

func TestRoundedDeviceCapacityIsNotEvidenceOfAQuotaRefusal(t *testing.T) {
	const line = "ValueError: Free memory on device cuda:0 (7.10/7.95 GiB) on startup is less than desired GPU memory utilization (0.9, 7.12 GiB)."
	if got := ClassifyWithLimit(line, 8*testGiB); len(got) != 0 {
		t.Fatalf("7.97 GiB would still fit an 8 GiB slice: %+v", got)
	}
}

func TestAllocatorOOMWithRoomInsideTheSliceIsNotAQuotaRefusal(t *testing.T) {
	for _, tc := range []struct {
		limit int64
		log   string
	}{
		{32, "torch.OutOfMemoryError: CUDA out of memory. Tried to allocate 544.00 MiB. GPU 0 has a total capacity of 32.00 GiB of which 29.19 GiB is free. Process 41 has 88.33 GiB memory in use."},
		{8, "torch.OutOfMemoryError: CUDA out of memory. Tried to allocate 128.00 MiB. GPU 0 has a total capacity of 8.00 GiB of which 7.90 GiB is free."},
		{16, "CUDA out of memory. Tried to allocate 512 MiB (GPU 0; 16 GiB total capacity; 512 MiB free;)"},
	} {
		causes := ClassifyWithLimit(tc.log, tc.limit*testGiB)
		if len(causes) != 1 || causes[0].Code != CodeCUDAOOM || causes[0].NeededBytes != 0 || causes[0].LimitBytes != 0 {
			t.Errorf("allocator failure must keep the engine evidence, not claim a quota refusal: %+v", causes)
		}
	}
}

func TestPPURefusalBeatsRoundedAllocatorNumbers(t *testing.T) {
	const refusal = "[vppu] DENIED hgMemAlloc_v2 device=0 request=8592031744 accounted=0 quota=8589934592"
	const rounded = "CUDA out of memory. Tried to allocate 8.00 GiB. GPU 0 has a total capacity of 8.00 GiB of which 8.00 GiB is free."
	got := MatchWithLimit([]string{refusal, rounded}, 8*testGiB)
	if len(got) == 0 || got[0].Code != CodeDGPUMemoryLimit || got[0].Device != 0 || got[0].RequestedBytes != 8592031744 || got[0].NeededBytes != 8592031744 || got[0].LimitBytes != 8*testGiB {
		t.Fatalf("expected exact PPU ledger refusal, got %+v", got)
	}
	if got[0].Fallback() != "dGPU memory limit reached on GPU 0: requested 8194 MiB with 8192 MiB available under the 8192 MiB quota (short by 2 MiB)" {
		t.Fatalf("rounding must not hide an overrun: %q", got[0].Fallback())
	}
	got = Match([]string{"[vppu] DENIED hgMemCreate device=1 request=1073741824 accounted=8053063680 quota=8589934592"})
	if len(got) != 1 || got[0].Device != 1 || got[0].RequestedBytes != testGiB || got[0].NeededBytes != 9126805504 {
		t.Fatalf("expected requested plus accounted memory, got %+v", got)
	}
	for _, line := range []string{
		"[vppu] DENIED hgMemCreate device=0 request=8 accounted=8 quota=16",
		"[vppu] DENIED hgMemCreate device=0 request=9223372036854775807 accounted=1 quota=16",
	} {
		if got := Match([]string{line}); len(got) != 0 {
			t.Fatalf("invalid denial counted as quota exhaustion: %+v", got)
		}
	}
	if got := Match([]string{"[vppu] DENIED hgMemAlloc_v2 device=0 request=1024: the ledger cannot account for it"}); len(got) != 0 {
		t.Fatalf("ledger failure is not quota exhaustion: %+v", got)
	}
}
