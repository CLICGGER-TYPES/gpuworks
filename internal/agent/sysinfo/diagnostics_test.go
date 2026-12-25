package sysinfo

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestFilterHardwareDmesgMatchesDriverNames(t *testing.T) {
	for line, want := range map[string]bool{
		"[1.0] devmm_shm_send_info_to_dev failed ret=-12":     true,
		"[1.0] oom_reaper: reaped process 999 (vllm)":         true,
		"[1.0] ascend_event_sched timeout":                    true,
		"[1.0] pcieport 0000:00:01.0: device lost":            true,
		"[1.0] NVRM: Xid (PCI:0000:3b:00): 79":                true,
		"[1.0] [drm:amdgpu_job_timedout] *ERROR* ring gfx":    true,
		"[1.0] input: Power Button as /devices/LNXSYSTM:00":   false,
		"[1.0] EXT4-fs (sda1): mounted filesystem, mushrooms": false,
	} {
		if got := len(FilterHardwareDmesg(line, 200, 1<<16)) > 0; got != want {
			t.Errorf("kept(%q) = %v, want %v", line, got, want)
		}
	}
}

func TestFilterHardwareDmesgKeepsTheLatestAtEitherBound(t *testing.T) {
	raw := strings.Repeat("gpu old "+strings.Repeat("x", 50)+"\n", 20) + "gpu newest\n"
	for name, got := range map[string]string{
		"bytes": string(FilterHardwareDmesg(raw, 200, 200)),
		"lines": string(FilterHardwareDmesg(raw, 2, 1<<16)),
	} {
		if !strings.HasSuffix(got, "gpu newest\n") || !strings.HasPrefix(got, "gpu old") || len(got) > 200 {
			t.Errorf("%s bound kept %q", name, got)
		}
	}
}

func TestReadHardwareDmesgSaysWhenItIsDenied(t *testing.T) {
	look, run := DiagLookPath, DiagRunCmd
	t.Cleanup(func() { DiagLookPath, DiagRunCmd = look, run })
	DiagLookPath = func(string) (string, error) { return "/usr/bin/dmesg", nil }
	DiagRunCmd = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("dmesg: read kernel buffer failed: Operation not permitted\n"), errors.New("exit status 1")
	}
	got, ok := ReadHardwareDmesg(context.Background())
	if !ok || !strings.Contains(string(got), "Operation not permitted") {
		t.Fatalf("denied dmesg = %q, %v", got, ok)
	}
}
