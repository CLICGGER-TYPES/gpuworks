package seed

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeepSeekV41AscendPrestartSkipsJemallocOnLargePages(t *testing.T) {
	_, spec := catalogSpec(t, "deepseek-ai/deepseek-v4.1-flash-1214", "w4a8-vllm-ascend-910b-dp8-dspark")
	ascend := t.TempDir()
	script := strings.ReplaceAll(spec.PreStartScript, "/usr/local/Ascend", ascend)
	jemalloc := filepath.Join(ascend, "ascend-toolkit", "latest", "cann-9.3.0", "lib64", "libjemalloc.so")
	if err := os.MkdirAll(filepath.Dir(jemalloc), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jemalloc, []byte("fixture"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, pagesize, want string
	}{
		{name: "4 KiB pages preload", pagesize: "4096", want: jemalloc + ":keep.so"},
		{name: "64 KiB pages skip", pagesize: "65536", want: "keep.so"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			getconf := filepath.Join(bin, "getconf")
			if err := os.WriteFile(getconf, []byte("#!/bin/sh\necho "+tc.pagesize+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("/bin/sh", "-c", "set -eu\nexport LD_PRELOAD=keep.so\n"+script+"\nprintf '%s' \"$LD_PRELOAD\"")
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("pre-start script: %v\n%s", err, stderr.String())
			}
			if got := strings.TrimSpace(string(out)); got != tc.want {
				t.Fatalf("LD_PRELOAD = %q, want %q (stderr: %s)", got, tc.want, stderr.String())
			}
		})
	}
}
