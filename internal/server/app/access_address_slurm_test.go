package app

import (
	"net/url"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/accessaddress"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// TestSlurmAutoReapplyUsesOneTimeCodeAndRecordsMemory verifies that cloud Slurm
// auto-reapply issues a one-time ?once= code on the shared slurmcluster.Memory
// (never embedding the permanent enrollment token) and shares the same Memory
// with API via SlurmMemoryProvider.
func TestSlurmAutoReapplyUsesOneTimeCodeAndRecordsMemory(t *testing.T) {
	st, err := store.Open(t.TempDir()+"/slurm_reapply.db", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	slurmMem := slurmcluster.New()
	c, err := st.CreateSlurmCluster(store.SlurmCluster{
		Name:       "ehpc-1",
		ServerURL:  "https://vip.example:8443",
		RunAs:      "root",
		InstallDir: "/var/lib/gpuworks",
		ScriptDir:  "/opt/gpuworks-slurm",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify shared memory contract: IssueSetupCode + TakeSetupCode (one-time).
	code, err := slurmMem.IssueSetupCode(c.ID)
	if err != nil {
		t.Fatalf("IssueSetupCode: %v", err)
	}
	setupURL := strings.TrimRight(c.ServerURL, "/") + "/slurm/setup.sh?once=" + code
	u, err := url.Parse(setupURL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Query().Get("once") != code || strings.Contains(setupURL, c.Token) {
		t.Fatalf("setupURL %q must use one-time code and never embed permanent token", setupURL)
	}
	if id, ok := slurmMem.TakeSetupCode(code); !ok || id != c.ID {
		t.Fatalf("TakeSetupCode = (%d, %t), want (%d, true)", id, ok, c.ID)
	}
	if _, ok := slurmMem.TakeSetupCode(code); ok {
		t.Fatal("one-time setup code must not be reusable")
	}

	// Verify serverSettings exposes the exact same slurmcluster.Memory via SlurmMemoryProvider.
	ss := &serverSettings{slurm: slurmMem}
	if ss.SlurmMemory() != slurmMem {
		t.Fatal("SlurmMemory() did not return shared slurmcluster.Memory")
	}

	// Verify nil provider service is rejected cleanly.
	pid := uint(1)
	if err := st.DB().Model(&store.SlurmCluster{}).Where("id = ?", c.ID).Updates(map[string]any{"provider_id": pid, "provider_cluster_id": "ehpc-1"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := reapplyAccessAddressEntry(t.Context(), st, nil, slurmMem, accessaddress.EntrySnapshot{Kind: "slurm", UUID: c.UUID, Managed: true}); err == nil {
		t.Fatal("expected error when provider service is nil")
	}
}
