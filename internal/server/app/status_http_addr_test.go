//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/serverconfig"
)

func TestStatusDiscoversHTTPAddrFromServerYAMLBesideDataDir(t *testing.T) {
	ready := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/readyz" {
			t.Errorf("unexpected readyz probe path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	}))
	defer ready.Close()
	_, port, err := net.SplitHostPort(ready.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	installDir := t.TempDir()
	dataDir := filepath.Join(installDir, "data")
	raftDir := filepath.Join(dataDir, "gpuworks.db.dqlite")
	if err := os.MkdirAll(raftDir, 0o700); err != nil {
		t.Fatal(err)
	}
	database := closedStatusPort(t)
	for name, content := range map[string]string{
		"info.yaml":                         statusIdentity(1, database, 0),
		"cluster.yaml":                      statusMembers(statusIdentity(1, database, 0)),
		"metadata1":                         "m",
		"0000000000000001-0000000000000001": "s",
	} {
		if err := os.WriteFile(filepath.Join(raftDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Record a non-loopback console address on the test server's port: status
	// must derive the loopback probe address 127.0.0.1:<port> (GWKS-788).
	if err := serverconfig.Write(serverconfig.Path(installDir), serverconfig.File{
		Listen:  serverconfig.Listen{Console: []string{"192.0.2.10:" + port}},
		DataDir: dataDir,
	}, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Chdir(installDir)
	report, err := ObserveClusterStatus(context.Background(), Config{DataDir: "./data"}, "", time.Second)
	if err != nil {
		t.Fatalf("ObserveClusterStatus without --http-addr failed: %v\n%s", err, report)
	}
	for _, want := range []string{
		"Overall: ready (business reads verified)\n",
		"HTTP 127.0.0.1:" + port + ": listening\n",
		"Business: open\n",
	} {
		if !strings.Contains(report, want) {
			t.Fatalf("report missing %q:\n%s", want, report)
		}
	}
}

func TestStatusReportsUnverifiedReasonWhenServerYAMLUnavailable(t *testing.T) {
	database := closedStatusPort(t)
	writeInstall := func(t *testing.T, configRel string, content string) string {
		t.Helper()
		installDir := t.TempDir()
		dataDir := filepath.Join(installDir, "data")
		raftDir := filepath.Join(dataDir, "gpuworks.db.dqlite")
		if err := os.MkdirAll(raftDir, 0o700); err != nil {
			t.Fatal(err)
		}
		for name, data := range map[string]string{
			"info.yaml":                         statusIdentity(1, database, 0),
			"cluster.yaml":                      statusMembers(statusIdentity(1, database, 0)),
			"metadata1":                         "m",
			"0000000000000001-0000000000000001": "s",
		} {
			if err := os.WriteFile(filepath.Join(raftDir, name), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if configRel != "" {
			cfgPath := filepath.Join(installDir, configRel)
			if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dataDir
	}

	for _, tc := range []struct {
		name       string
		configRel  string
		content    string
		wantReason string
	}{
		{
			name:       "missing server.yaml",
			wantReason: "server.yaml not found beside data directory",
		},
		{
			name:       "invalid server.yaml",
			configRel:  "server.yaml",
			content:    "unknown_key: true\n",
			wantReason: "server.yaml could not be read",
		},
		{
			name:       "empty listen section",
			configRel:  "server.yaml",
			content:    "data_dir: ./data\n",
			wantReason: "server.yaml records no listen address",
		},
		{
			name:       "mismatched data_dir",
			configRel:  "server.yaml",
			content:    "listen:\n  console: [\"127.0.0.1:8800\"]\ndata_dir: /elsewhere/data\n",
			wantReason: "server.yaml data_dir does not match",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := writeInstall(t, tc.configRel, tc.content)
			report, err := ObserveClusterStatus(context.Background(), Config{DataDir: dataDir}, "", time.Second)
			if err != nil {
				t.Fatalf("ObserveClusterStatus returned error: %v\n%s", err, report)
			}
			want := "Overall: unverified (" + tc.wantReason + "; supply --http-addr to check business readiness)\n"
			if !strings.Contains(report, want) {
				t.Fatalf("missing %q:\n%s", want, report)
			}
		})
	}
}

func TestStatusDiscoversClosedBusinessFromServerConfigDir(t *testing.T) {
	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answerNotReady(w)
	}))
	defer closed.Close()
	_, port, err := net.SplitHostPort(closed.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	installDir := t.TempDir()
	dataDir := filepath.Join(installDir, "data")
	raftDir := filepath.Join(dataDir, "gpuworks.db.dqlite")
	if err := os.MkdirAll(raftDir, 0o700); err != nil {
		t.Fatal(err)
	}
	database := closedStatusPort(t)
	for name, content := range map[string]string{
		"info.yaml":                         statusIdentity(1, database, 0),
		"cluster.yaml":                      statusMembers(statusIdentity(1, database, 0)),
		"metadata1":                         "m",
		"0000000000000001-0000000000000001": "s",
	} {
		if err := os.WriteFile(filepath.Join(raftDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sharedCfg := filepath.Join(installDir, "server-config", serverconfig.FileName)
	if err := os.MkdirAll(filepath.Dir(sharedCfg), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := serverconfig.Write(sharedCfg, serverconfig.File{
		Listen:  serverconfig.Listen{Console: []string{"0.0.0.0:" + port}},
		DataDir: dataDir,
	}, 0o600); err != nil {
		t.Fatal(err)
	}

	report, err := ObserveClusterStatus(context.Background(), Config{DataDir: dataDir}, "", time.Second)
	if !errors.Is(err, ErrBusinessStatusNotReady) {
		t.Fatalf("expected ErrBusinessStatusNotReady, got %v\n%s", err, report)
	}
	if !strings.Contains(report, "Overall: not ready (business: member business service is not ready)\n") {
		t.Fatalf("unexpected report:\n%s", report)
	}
}

func TestStatusProbeAddrPrefersLoopbackOnConsolePort(t *testing.T) {
	for _, tc := range []struct {
		name   string
		listen serverconfig.Listen
		want   string
	}{
		{
			name:   "non-loopback console prefers added loopback",
			listen: serverconfig.Listen{Console: []string{"10.0.0.5:8800"}},
			want:   "127.0.0.1:8800",
		},
		{
			name:   "separate gateway and console ports prefer console port loopback",
			listen: serverconfig.Listen{Console: []string{"10.0.0.5:8800"}, Gateway: []string{"10.0.0.5:8000"}},
			want:   "127.0.0.1:8800",
		},
		{
			name:   "wildcard ipv4 becomes ipv4 loopback",
			listen: serverconfig.Listen{Console: []string{"0.0.0.0:9100"}},
			want:   "127.0.0.1:9100",
		},
		{
			name:   "wildcard ipv6 becomes ipv6 loopback",
			listen: serverconfig.Listen{Console: []string{"[::]:9200"}},
			want:   "[::1]:9200",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := statusProbeAddr(tc.listen); got != tc.want {
				t.Fatalf("statusProbeAddr(%+v) = %q, want %q", tc.listen, got, tc.want)
			}
		})
	}
}
