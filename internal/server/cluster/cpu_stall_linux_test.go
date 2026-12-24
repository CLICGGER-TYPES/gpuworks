package cluster

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCgroupCPUParsers(t *testing.T) {
	v2, v1 := parseProcSelfCgroup("0::/system.slice/gpuworks.service\n")
	if v2 != "/system.slice/gpuworks.service" || v1 != "" {
		t.Fatalf("v2 parse = (%q, %q)", v2, v1)
	}
	v2, v1 = parseProcSelfCgroup("4:cpu,cpuacct:/system.slice/gpuworks.service\n0::/system.slice/gpuworks.service\n")
	if v2 != "/system.slice/gpuworks.service" || v1 != "/system.slice/gpuworks.service" {
		t.Fatalf("hybrid parse = (%q, %q)", v2, v1)
	}

	if d, ok := parseCgroupCPUStat("usage_usec 100\nnr_throttled 12\nthrottled_usec 950000\n", false); !ok || d != 950*time.Millisecond {
		t.Fatalf("v2 cpu.stat = %v %v, want 950ms true", d, ok)
	}
	if _, ok := parseCgroupCPUStat("usage_usec 100\nuser_usec 80\n", false); ok {
		t.Fatal("v2 cpu.stat without throttled_usec reported ok")
	}
	if d, ok := parseCgroupCPUStat("nr_periods 10\nnr_throttled 9\nthrottled_time 850000000\n", true); !ok || d != 850*time.Millisecond {
		t.Fatalf("v1 cpu.stat = %v %v, want 850ms true", d, ok)
	}
	if d, ok := parseCgroupCPUPressureFull("some avg10=12.00 avg60=5.00 avg300=1.00 total=123456\nfull avg10=90.00 avg60=10.00 avg300=2.00 total=4500000\n"); !ok || d != 4500*time.Millisecond {
		t.Fatalf("cpu.pressure = %v %v, want 4500ms true", d, ok)
	}

	root := t.TempDir()
	unitDir := filepath.Join(root, "system.slice", "gpuworks.service")
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unitDir, "cpu.stat"), []byte("throttled_usec 1000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unitDir, "cpu.pressure"), []byte("full avg10=0.00 total=2000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	statPath, pressurePath, isV1 := resolveCgroupCPUFiles("0::/system.slice/gpuworks.service\n", root)
	if statPath != filepath.Join(unitDir, "cpu.stat") || pressurePath != filepath.Join(unitDir, "cpu.pressure") || isV1 {
		t.Fatalf("resolveCgroupCPUFiles = (%q, %q, %v)", statPath, pressurePath, isV1)
	}
}
