package assets

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Use the shipped probe and its own glibc. The host running the Go tests
// may have an older loader than the preloaded Ascend library requires.
func unpackAscendProbe(t *testing.T, dir string) {
	t.Helper()
	image, err := OpenPartitionProbeImage()
	if err != nil {
		t.Fatal(err)
	}
	defer image.Close()
	gz, err := gzip.NewReader(image)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	archive := tar.NewReader(gz)
	for {
		h, err := archive.Next()
		if err != nil {
			t.Fatalf("probe layer: %v", err)
		}
		if filepath.Base(h.Name) == "layer.tar" {
			break
		}
	}
	layer := tar.NewReader(archive)
	for {
		h, err := layer.Next()
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Base(h.Name)
		if strings.HasPrefix(name, "ld-linux-") {
			name = "loader"
		} else if name != "probe" && name != "libc.so.6" && name != "libdl.so.2" {
			continue
		}
		data, err := io.ReadAll(layer)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0700); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAscendRuntimeHBM(t *testing.T) {
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		t.Skip("requires a Linux Ascend asset")
	}
	cc, err := exec.LookPath("cc")
	if err != nil {
		if os.Getenv("GPUWORKS_TEST_STRICT") == "1" {
			t.Fatal(err)
		}
		t.Skip("C compiler unavailable")
	}
	dir := t.TempDir()
	unpackAscendProbe(t, dir)
	lib, err := filepath.Abs("bin/runtime-assets/ascend/linux-" + runtime.GOARCH + "/libvruntime.so")
	if err != nil {
		t.Fatal(err)
	}
	compile := func(name string, flags ...string) string {
		t.Helper()
		out := filepath.Join(dir, name)
		args := []string{"-Wall", "-Wextra", "-Werror", "-shared", "-fPIC", "-Wl,-soname,libc_sec.so",
			"testdata/ascend_hbm_fixture.c", "-ldl", "-o", out}
		if log, err := exec.CommandContext(t.Context(), cc, append(args, flags...)...).CombinedOutput(); err != nil {
			t.Fatalf("compile driver: %v\n%s", err, log)
		}
		return out
	}
	driver := compile("driver.so")
	legacy := compile("legacy.so", "-DOMIT_V2")
	partial := compile("partial.so", "-DOMIT_V2_HBM")
	const unsupported = "rc=65534 total_kb=0"
	const slice = "rc=0 total_kb=4194304"
	const full = "rc=0 total_kb=33554432"
	for _, tc := range []struct {
		name, mode string
		exit       int
		want       string
	}{
		{"950DT 96 GiB with legacy symbols", "", 0, slice},
		{"quota exceeds v2 capacity", "SMALL_CARD", 4, "rc=0 total_kb=2097152"},
		{"real DSMI takes priority", "DSMI_OK", 0, slice},
		{"older driver without v2", "LEGACY", 0, slice},
		{"unsupported and no v2", "NO_V2", 4, unsupported},
		{"v2 missing HBM entry point", "PARTIAL_V2", 4, unsupported},
		{"other DSMI error", "DSMI_ERROR", 4, "rc=87 total_kb=0"},
		{"hook disabled", "DISABLED", 4, unsupported},
		{"no slice config", "NO_CONFIG", 4, unsupported},
		{"another card with DSMI", "OTHER_DSMI", 4, full},
		{"another card without DSMI", "OTHER_CARD", 4, unsupported},
		{"DSMI reverse mapping failed", "DSMI_MAP_ERROR", 4, unsupported},
		{"v2 initialization failed", "INIT_ERROR", 4, unsupported},
		{"v2 mapping failed", "MAP_ERROR", 4, unsupported},
		{"v2 mapping returned no ID", "EMPTY_ID", 4, unsupported},
		{"v2 reverse mapping failed", "REVERSE_ERROR", 4, unsupported},
		{"v2 wrong physical card", "WRONG_CARD", 4, unsupported},
		{"v2 query failed after write", "HBM_ERROR", 4, unsupported},
		{"v2 empty capacity", "ZERO", 4, unsupported},
		{"v2 overflowing capacity", "OVERFLOW", 4, unsupported},
		{"v2 impossible usage", "BAD_USAGE", 4, unsupported},
		{"driver calls DSMI during v2 init", "REENTER", 0, slice},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := t.TempDir()
			config := "physical-npu-id=7\nvirtual-npu-id=0\naicore-quota=25\nmemory-quota=4096\nshm-id=test\nscheduling-policy=2\n"
			if tc.mode != "NO_CONFIG" {
				if err := os.WriteFile(filepath.Join(work, "npu_info.config"), []byte(config), 0600); err != nil {
					t.Fatal(err)
				}
			}
			vendor := driver
			switch tc.mode {
			case "NO_V2", "LEGACY":
				vendor = legacy
			case "PARTIAL_V2":
				vendor = partial
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, filepath.Join(dir, "loader"), "--library-path", dir,
				"--preload", lib+":"+vendor, filepath.Join(dir, "probe"))
			cmd.Dir = work
			cmd.Env = []string{"FIXTURE=" + tc.mode, fmt.Sprintf("ENPU_DSMI_HOOK=%t", tc.mode != "DISABLED"),
				"GPUWORKS_PARTITION_PROBE_DEVICE=7", "GPUWORKS_PARTITION_PROBE_BACKEND=ascend-dgpu",
				"GPUWORKS_PARTITION_PROBE_QUOTA_MIB=4096"}
			out, err := cmd.CombinedOutput()
			want := "physical_id=7 logical_id=0 " + tc.want + " quota_mib=4096"
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.exit || !strings.Contains(string(out), want) {
				t.Fatalf("want exit %d and %q, got %v\n%s", tc.exit, want, err, out)
			}
		})
	}
}
