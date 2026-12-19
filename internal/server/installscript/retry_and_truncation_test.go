package installscript

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// ADR 0147 decision 9: a truncated install script piped into sh must execute
// nothing (no directory created, no binary downloaded, no configuration written).
func TestTruncatedInstallScriptExecutesNothing(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	cutAt := strings.Index(Script, "mv -f \"$TMP_BIN\" \"$BIN\"")
	if cutAt <= 0 {
		t.Fatal("cannot locate cut point in Script")
	}
	for _, tc := range []struct {
		name  string
		input string
	}{
		{"mid-body", Script[:cutAt]},
		{"missing final invocation", strings.TrimSuffix(Script, "gw_main \"$@\"\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installDir := filepath.Join(t.TempDir(), "should-not-exist")
			cmd := exec.Command("sh", "-s", "--", "--server", "http://127.0.0.1:9", "--token", "t", "--install-dir", installDir, "--no-systemd")
			cmd.Stdin = strings.NewReader(tc.input)
			_, _ = cmd.CombinedOutput()
			if _, err := os.Stat(installDir); !os.IsNotExist(err) {
				t.Fatalf("truncated script created installDir %s (err=%v)", installDir, err)
			}
		})
	}
}

// GWKS-1027 / ADR 0147 decision 9: downloading /dl/gpuworks-agent-* inside
// install.sh retries transient 503 refusals with Retry-After during leadership
// handover and completes installation cleanly.
func TestInstallScriptRetriesAgentDownloadOnTransient503(t *testing.T) {
	realCurl, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("no curl")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/dl/gpuworks-agent-") {
			http.NotFound(w, r)
			return
		}
		if hits.Add(1) <= 2 {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Gpuworks-Refusal", "no_known_leader")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"code":"CLUSTER_MEMBER_NOT_READY","error":"member business service is not ready","retry":true}` + "\n"))
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("#!/bin/sh\nexit 0\n"))
	}))
	defer srv.Close()

	dir, home := t.TempDir(), t.TempDir()
	for _, tool := range []string{"sh", "cat", "cp", "sed", "mkdir", "rm", "chmod", "mv", "printf", "echo", "nohup", "tr", "awk", "uname", "id"} {
		real, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("no %s", tool)
		}
		if err := os.Symlink(real, filepath.Join(dir, tool)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(realCurl, filepath.Join(dir, "curl")); err != nil {
		t.Fatal(err)
	}

	installDir := filepath.Join(t.TempDir(), "agent")
	cmd := exec.Command(filepath.Join(dir, "sh"), "-c", Script, "install.sh", "--server", srv.URL, "--token", "tok", "--install-dir", installDir)
	cmd.Env = []string{"PATH=" + dir, "HOME=" + home, "GPUWORKS_NO_SYSTEMD=1"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install.sh failed across transient 503 on /dl/: %v\n%s", err, out)
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("download hits = %d, want 3 (2 refused + 1 succeeded)", got)
	}
	if _, err := os.Stat(filepath.Join(installDir, "gpuworks-agent")); err != nil {
		t.Fatalf("agent binary missing: %v", err)
	}
}
