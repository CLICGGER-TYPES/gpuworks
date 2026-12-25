package app

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/agent/sysinfo"
	"gpuworks.ai/gpuworks/internal/proto"
)

func TestDoctorHostMemoryFactsAndTextRendering(t *testing.T) {
	origPage := doctorPageSize
	origRead := doctorReadFile
	origShm := doctorStatShm
	origMount := doctorMountTable
	origMac := doctorOnMac
	t.Cleanup(func() {
		doctorPageSize = origPage
		doctorReadFile = origRead
		doctorStatShm = origShm
		doctorMountTable = origMount
		doctorOnMac = origMac
	})

	doctorOnMac = false
	doctorPageSize = func() int { return 4096 }
	doctorReadFile = func(path string) ([]byte, error) {
		switch path {
		case "/sys/kernel/mm/transparent_hugepage/enabled":
			return []byte("always [madvise] never\n"), nil
		case "/sys/kernel/mm/transparent_hugepage/shmem_enabled":
			return []byte("always within_size [advise] never deny force\n"), nil
		default:
			return nil, os.ErrNotExist
		}
	}
	doctorStatShm = func(path string) (int64, int64, bool) {
		return 512 << 30, 500 << 30, true
	}
	doctorMountTable = func() ([]byte, error) {
		return []byte("25 18 0:24 / /dev/shm rw,nosuid,nodev shared:4 - tmpfs tmpfs rw,size=536870912k,huge=advise\n"), nil
	}

	r := proto.DoctorReport{
		Host: &proto.DoctorHost{
			Hostname:      "ascend-01",
			OS:            "linux",
			Arch:          "arm64",
			Kernel:        "5.10.0",
			CPUModel:      "Kunpeng",
			CPUCores:      64,
			MemTotalBytes: 1024 << 30,
			MemAvailBytes: 900 << 30,
		},
	}
	doctorHostMemoryFacts(&r)
	if r.Host.PageSizeBytes != 4096 || r.Host.THPEnabled != "madvise" || r.Host.THPShmemEnabled != "advise" {
		t.Fatalf("memory facts = %+v", r.Host)
	}
	if r.Host.Shm == nil || r.Host.Shm.TotalBytes != 512<<30 || !strings.Contains(r.Host.Shm.MountOptions, "huge=advise") {
		t.Fatalf("shm = %+v", r.Host.Shm)
	}
	text := renderDoctorText(r)
	if !strings.Contains(text, "pages     4 KiB  thp=madvise  shmem_thp=advise") {
		t.Fatalf("rendered text missing pages line:\n%s", text)
	}
	if !strings.Contains(text, "shm       /dev/shm  512.0 GiB total, 500.0 GiB available") || !strings.Contains(text, "huge=advise") {
		t.Fatalf("rendered text missing shm line:\n%s", text)
	}
}

func TestStreamDiagnosticsIncludesHardwareDmesgAndHCCNLinks(t *testing.T) {
	origLook := sysinfo.DiagLookPath
	origRun := sysinfo.DiagRunCmd
	origDavinci := sysinfo.DiagDavinciDev
	t.Cleanup(func() {
		sysinfo.DiagLookPath = origLook
		sysinfo.DiagRunCmd = origRun
		sysinfo.DiagDavinciDev = origDavinci
	})

	sysinfo.DiagLookPath = func(name string) (string, error) {
		switch name {
		case "dmesg", "hccn_tool":
			return "/usr/bin/" + name, nil
		default:
			return "", os.ErrNotExist
		}
	}
	sysinfo.DiagDavinciDev = func() ([]string, error) {
		return []string{"/dev/davinci0", "/dev/davinci1"}, nil
	}
	sysinfo.DiagRunCmd = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "dmesg" {
			return []byte("[Mon] normal noise line\n[Mon] devmm_shm_send_info_to_dev failed ret=-12 (207001)\n[Mon] Out of memory: Killed process 999\n"), nil
		}
		if strings.HasSuffix(name, "hccn_tool") {
			if len(args) >= 3 && args[2] == "-link" {
				return []byte("link status: UP\n"), nil
			}
			return []byte("tls switch[0]\n"), nil
		}
		return nil, os.ErrNotExist
	}

	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "agent.log"), []byte("time=2026-12-25T10:00:00Z level=INFO msg=ok\n"), 0o600)
	nl := &nodeLogs{}
	nl.deps.logDir = func() string { return dir }
	nl.deps.stateDir = func() string { return dir }

	var buf bytes.Buffer
	if err := nl.streamDiagnostics(context.Background(), nil, &buf); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&buf)
	got := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(tr)
		got[h.Name] = string(raw)
	}
	if !strings.Contains(got["dmesg-hardware.log"], "devmm_shm_send_info_to_dev") || strings.Contains(got["dmesg-hardware.log"], "normal noise line") {
		t.Fatalf("dmesg-hardware.log = %q", got["dmesg-hardware.log"])
	}
	if !strings.Contains(got["accelerator-links.txt"], "npu0: link=[link status: UP] tls=[tls switch[0]]") ||
		!strings.Contains(got["accelerator-links.txt"], "npu1:") {
		t.Fatalf("accelerator-links.txt = %q", got["accelerator-links.txt"])
	}
}
