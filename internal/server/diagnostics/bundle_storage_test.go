package diagnostics

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestBundleDiskFullOnWorkDirRecordsCodedErrorAndAllPlannedItems(t *testing.T) {
	m, nodes, _ := newManager(t)
	termForCollections(t, m, time.Second)
	logFile := filepath.Join(t.TempDir(), "server.log")
	if err := os.WriteFile(logFile, []byte("2026-12-08T10:00:00Z INFO ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nodes.online["n1"] = true
	m.SetSources(&fakeSources{
		logFile: logFile,
		nodeTar: map[string][]byte{
			"n1": tarOf(t, map[string]string{"agent.log": "2026-12-08T10:00:00Z INFO agent\n"}),
		},
	})
	if err := os.MkdirAll(m.BundleDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	m.fs = &bundleFS{
		mkdirAll: func(path string, perm os.FileMode) error {
			if strings.HasSuffix(path, ".work") {
				return &os.PathError{Op: "mkdir", Path: path, Err: syscall.ENOSPC}
			}
			return os.MkdirAll(path, perm)
		},
	}

	b, err := m.StartBundle(context.Background(), BundleRequest{
		RequestedBy:   "admin",
		NodeUUIDs:     []string{"n1"},
		InstanceUUIDs: []string{"inst-1"},
		Doctor:        true,
	})
	if err != nil {
		t.Fatalf("StartBundle: %v", err)
	}
	done := waitBundle(t, m, b.ID)
	if done.State != "failed" {
		t.Fatalf("state = %q, want failed", done.State)
	}
	if done.Code != messages.ErrorDiagnosticsCollectionStorageFull {
		t.Fatalf("code = %q, want %q (error=%q)", done.Code, messages.ErrorDiagnosticsCollectionStorageFull, done.Error)
	}
	if done.Params == nil || done.Params.Path != m.BundleDir() || done.Params.AvailableBytes == nil || done.Params.TotalBytes == nil {
		t.Fatalf("params = %+v, want path=%q with available_bytes and total_bytes", done.Params, m.BundleDir())
	}

	byPath := map[string]BundleItem{}
	for _, it := range done.Items {
		byPath[it.Path] = it
	}
	for _, want := range []struct {
		path string
		id   string
	}{
		{"server/disk.json", BundleItemServerDisk},
		{"server/host-identity.json", BundleItemServerHost},
		{"server/gpuworks-server.log", BundleItemServerLog},
		{"nodes/n1/agent.log", BundleItemNodeAgentLog},
		{"nodes/n1/doctor.json", BundleItemNodeDoctor},
		{"instances/inst-1.log", BundleItemInstanceLog},
	} {
		it, ok := byPath[want.path]
		if !ok {
			t.Fatalf("missing planned item %q in failed bundle items: %+v", want.path, done.Items)
		}
		if it.ID() != want.id || it.Status != proto.CheckFail || it.Code != messages.CheckDiagnosticsItemStageFailed || !strings.Contains(it.Evidence, syscall.ENOSPC.Error()) {
			t.Fatalf("item %q = %+v (id=%q), want fail/%s with ENOSPC evidence", want.path, it, it.ID(), messages.CheckDiagnosticsItemStageFailed)
		}
	}

	// Once space is freed, the next collection succeeds normally.
	m.fs = nil
	next, err := m.StartBundle(context.Background(), BundleRequest{
		RequestedBy: "admin",
		NodeUUIDs:   []string{"n1"},
		Doctor:      true,
	})
	if err != nil {
		t.Fatalf("StartBundle after recovery: %v", err)
	}
	recovered := waitBundle(t, m, next.ID)
	if recovered.State != "ready" {
		t.Fatalf("recovered bundle = %+v, want ready", recovered)
	}
}

func TestBundleDiskFullOnPackPreservesPerItemStatusesAndSetsStorageFullCode(t *testing.T) {
	m, nodes, _ := newManager(t)
	termForCollections(t, m, time.Second)
	logFile := filepath.Join(t.TempDir(), "server.log")
	if err := os.WriteFile(logFile, []byte("2026-12-08T10:00:00Z INFO ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nodes.online["n1"] = true
	m.SetSources(&fakeSources{
		logFile: logFile,
		nodeTar: map[string][]byte{
			"n1": tarOf(t, map[string]string{"agent.log": "2026-12-08T10:00:00Z INFO agent\n"}),
		},
	})
	m.fs = &bundleFS{
		createFile: func(path string) (*os.File, error) {
			if strings.HasSuffix(path, ".tar.gz.tmp") {
				return nil, &os.PathError{Op: "open", Path: path, Err: syscall.ENOSPC}
			}
			return os.Create(path)
		},
	}

	b, err := m.StartBundle(context.Background(), BundleRequest{
		RequestedBy: "admin",
		NodeUUIDs:   []string{"n1"},
		Doctor:      true,
	})
	if err != nil {
		t.Fatalf("StartBundle: %v", err)
	}
	done := waitBundle(t, m, b.ID)
	if done.State != "failed" || done.Code != messages.ErrorDiagnosticsCollectionStorageFull {
		t.Fatalf("bundle = %+v, want failed with %s", done, messages.ErrorDiagnosticsCollectionStorageFull)
	}
	if done.Params == nil || done.Params.Path != m.BundleDir() {
		t.Fatalf("params = %+v, want path=%q", done.Params, m.BundleDir())
	}
	foundAgent, foundDoctor := false, false
	for _, it := range done.Items {
		switch it.ID() {
		case BundleItemNodeAgentLog:
			foundAgent = true
			if it.Status != proto.CheckPass {
				t.Fatalf("agent log item = %+v, want pass", it)
			}
		case BundleItemNodeDoctor:
			foundDoctor = true
			if it.Status != proto.CheckPass {
				t.Fatalf("doctor item = %+v, want pass", it)
			}
		}
	}
	if !foundAgent || !foundDoctor {
		t.Fatalf("missing node items after pack ENOSPC: agent=%v doctor=%v items=%+v", foundAgent, foundDoctor, done.Items)
	}
}

func TestBundleDiskFullOnNodeStagingRecordsStageFailedAndFinishesRest(t *testing.T) {
	m, nodes, _ := newManager(t)
	termForCollections(t, m, time.Second)
	logFile := filepath.Join(t.TempDir(), "server.log")
	if err := os.WriteFile(logFile, []byte("2026-12-08T10:00:00Z INFO ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nodes.online["n1"] = true
	m.SetSources(&fakeSources{
		logFile: logFile,
		nodeTar: map[string][]byte{
			"n1": tarOf(t, map[string]string{"agent.log": "2026-12-08T10:00:00Z INFO agent\n"}),
		},
	})
	m.fs = &bundleFS{
		createFile: func(path string) (*os.File, error) {
			if strings.Contains(path, filepath.Join("nodes", "n1")) {
				return nil, fmt.Errorf("create %s: %w", path, syscall.ENOSPC)
			}
			return os.Create(path)
		},
	}

	b, err := m.StartBundle(context.Background(), BundleRequest{
		RequestedBy: "admin",
		NodeUUIDs:   []string{"n1"},
		Doctor:      true,
	})
	if err != nil {
		t.Fatalf("StartBundle: %v", err)
	}
	done := waitBundle(t, m, b.ID)
	if done.State != "ready" {
		t.Fatalf("bundle state = %q (%q), want ready with per-item stage failures", done.State, done.Error)
	}
	byPath := map[string]BundleItem{}
	for _, it := range done.Items {
		byPath[it.Path] = it
	}
	for _, p := range []string{"nodes/n1/agent.log", "nodes/n1/doctor.json"} {
		it, ok := byPath[p]
		if !ok || it.Status != proto.CheckFail || it.Code != messages.CheckDiagnosticsItemStageFailed {
			t.Fatalf("item %q = %+v (ok=%v), want fail/%s", p, it, ok, messages.CheckDiagnosticsItemStageFailed)
		}
	}
	if it, ok := byPath["server/gpuworks-server.log"]; !ok || it.Status != proto.CheckPass {
		t.Fatalf("server log item = %+v (ok=%v), want pass", it, ok)
	}
}

func TestBeginBundleDiskFullCancelsChildContextAndRecordsFailedBundle(t *testing.T) {
	m, _, _ := newManager(t)
	termForCollections(t, m, time.Second)
	m.SetSources(&fakeSources{})
	m.fs = &bundleFS{
		mkdirAll: func(path string, _ os.FileMode) error {
			return &os.PathError{Op: "mkdir", Path: path, Err: syscall.ENOSPC}
		},
	}

	_, err := m.StartBundle(context.Background(), BundleRequest{
		RequestedBy: "admin",
		NodeUUIDs:   []string{"n1"},
		Doctor:      true,
	})
	if err == nil {
		t.Fatal("StartBundle succeeded on BundleDir ENOSPC")
	}
	if !strings.Contains(err.Error(), "diagnostics directory is full") {
		t.Fatalf("unexpected error: %v", err)
	}
	list := m.Bundles()
	if len(list) != 1 || list[0].State != "failed" || list[0].Code != messages.ErrorDiagnosticsCollectionStorageFull {
		t.Fatalf("bundles = %+v, want one failed %s bundle", list, messages.ErrorDiagnosticsCollectionStorageFull)
	}
	foundAgent, foundDoctor := false, false
	for _, it := range list[0].Items {
		if it.ID() == BundleItemNodeAgentLog && it.Status == proto.CheckFail && it.Code == messages.CheckDiagnosticsItemStageFailed {
			foundAgent = true
		}
		if it.ID() == BundleItemNodeDoctor && it.Status == proto.CheckFail && it.Code == messages.CheckDiagnosticsItemStageFailed {
			foundDoctor = true
		}
	}
	if !foundAgent || !foundDoctor {
		t.Fatalf("missing planned node items on beginBundle ENOSPC: %+v", list[0].Items)
	}
}
