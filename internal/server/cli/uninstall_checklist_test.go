package cli

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	_ "github.com/glebarez/go-sqlite"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/selfinstall"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/testport"
)

// checklistListen is a loopback address nothing holds. An uninstall that is
// not a preview checks that the installation's addresses were released; a
// server.yaml without a listen section makes that the default port, which
// another server on the test host may hold.
func checklistListen(t *testing.T) serverconfig.Listen {
	t.Helper()
	return serverconfig.Listen{Console: []string{testport.Address(t)}}
}

// This fixture is the schema the migrations really produce (store.Open), in
// WAL mode, rather than hand-written tables: a hand-made CREATE TABLE repeats
// whatever column names the inventory query assumed, which is how a query of
// a column that does not exist once passed here. Rows name their columns, and
// secret-bearing columns ensure checklist projections stay safe.
func serverChecklistFixture(t *testing.T) (selfinstall.Layout, *sql.DB) {
	t.Helper()
	layout := selfinstall.NewLayout(t.TempDir(), "", "")
	layout.UnitDir, layout.LaunchdDir = t.TempDir(), t.TempDir()
	if err := os.MkdirAll(layout.DataDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := serverconfig.Write(layout.ConfigPath(), serverconfig.File{DataDir: layout.DataDir, Log: serverconfig.Log{File: layout.LogFile()}, Listen: checklistListen(t)}, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(layout.Binary(), []byte("fixture binary"), 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(layout.DataDir, "gpuworks.db")
	st, err := store.Open(path, bus.New())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		t.Fatal(err)
	}
	return layout, db
}

func TestUninstallCLIPreviewsPersistedWorkloadsWithoutChangingDatabase(t *testing.T) {
	layout, db := serverChecklistFixture(t)
	for _, query := range []string{
		`INSERT INTO nodes (id, uuid, name, state, token) VALUES (7,'node-7','gpu node','offline','DO-NOT-LEAK-node-token')`,
		`INSERT INTO deployments (id, tenant_id, owner_account_id, name, desired_state) VALUES (8,1,0,'chat model','active')`,
		`INSERT INTO instances (id, tenant_id, uuid, deployment_id, node_id, state, container_id, api_port, gp_uindexes) VALUES (9,1,'instance-9',8,7,'running','gpuworks-instance',8000,'[0]')`,
		`INSERT INTO provider_instances (id, provider_id, external_id, name, power, node_id, ssh_connections) VALUES (1,2,'vendor-vm','rented vm','running',7,'DO-NOT-LEAK-ssh')`,
		`INSERT INTO cloud_resource_leases (id, provider_id, cloud_host_id, node_uuid, instance_uuid, resource_type, resource_id, amount, unit, state) VALUES (1,2,3,'node-7','instance-9','gpu','gpu-id',1,'card','reserved')`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	before, err := os.ReadFile(filepath.Join(layout.DataDir, "gpuworks.db"))
	if err != nil {
		t.Fatal(err)
	}
	streams, out := uninstallStreams("", false)
	err = runUninstallCLI(context.Background(), []string{"--dir", layout.Dir, "--dry-run", "--json"}, streams, func(ctx context.Context, _ selfinstall.Layout, req selfinstall.UninstallRequest, streams *selfinstall.IO) (selfinstall.UninstallReport, error) {
		return selfinstall.New(layout, selfinstall.Deps{Run: new(uninstallRecordingRunner)}, streams).Uninstall(ctx, req, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Checklist []struct {
			ID, Status, Summary string
			Details             []string
		} `json:"checklist"`
	}
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Checklist) == 0 {
		t.Fatalf("missing resource checklist: %s", out)
	}
	for id, want := range map[string]string{"server.nodes": "unknown", "server.deployments": "blocked", "server.instances": "blocked", "server.provider_instances": "unknown", "server.cloud_leases": "blocked"} {
		found := false
		for _, item := range result.Checklist {
			if item.ID == id {
				found = true
				if item.Status != want {
					t.Errorf("%s=%s", id, item.Status)
				}
			}
		}
		if !found {
			t.Errorf("missing %s: %s", id, out)
		}
	}
	if !strings.Contains(out.String(), "instance-9") || !strings.Contains(out.String(), "persisted") || strings.Contains(out.String(), "DO-NOT-LEAK") {
		t.Fatalf("unsafe or incomplete evidence: %s", out)
	}
	after, _ := os.ReadFile(filepath.Join(layout.DataDir, "gpuworks.db"))
	if string(before) != string(after) {
		t.Fatal("preview changed database")
	}
	if _, err := os.Stat(layout.LockPath()); !os.IsNotExist(err) {
		t.Fatalf("preview created lock: %v", err)
	}
}

// All external commands have explicit fixture behavior. A ps failure must not
// accidentally turn the default resource gate into successful cleanup.
type checklistRunner struct{ commands []selfinstall.Command }

func (r *checklistRunner) Run(_ context.Context, cmd selfinstall.Command) error {
	r.commands = append(r.commands, cmd)
	return fmt.Errorf("unexpected mutating command: %s", cmd.Path)
}
func (r *checklistRunner) Output(_ context.Context, cmd selfinstall.Command) (string, error) {
	if cmd.Path == "ps" {
		return fmt.Sprintf("%d fixture-test-process\n", os.Getpid()), nil
	}
	if len(cmd.Args) == 1 && cmd.Args[0] == "version" {
		return "gpuworks fixture (test, 2026-01-01)\n", nil
	}
	return "", fmt.Errorf("unexpected observation command: %s", cmd.Path)
}

func runChecklistFixture(t *testing.T, layout selfinstall.Layout, args []string) ([]byte, error) {
	t.Helper()
	streams, out := uninstallStreams("", false)
	err := runUninstallCLI(t.Context(), append([]string{"--dir", layout.Dir, "--json"}, args...), streams, func(ctx context.Context, _ selfinstall.Layout, req selfinstall.UninstallRequest, streams *selfinstall.IO) (selfinstall.UninstallReport, error) {
		return selfinstall.New(layout, selfinstall.Deps{Run: new(checklistRunner), Euid: func() int { return 1000 }}, streams).Uninstall(ctx, req, nil)
	})
	return out.Bytes(), err
}

func TestUninstallCLIBlocksActiveOrUnreadableResourcesBeforeCleanup(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		breakDB     bool
	}{
		{name: "running instance", query: `INSERT INTO instances (id, tenant_id, uuid, deployment_id, node_id, state, container_id, api_port, gp_uindexes) VALUES (9,1,'instance-active',8,7,'running','workload',8000,'[0]')`},
		{name: "draining instance", query: `INSERT INTO instances (id, tenant_id, uuid, deployment_id, node_id, state, container_id, api_port, gp_uindexes) VALUES (9,1,'instance-active',8,7,'draining','workload',8000,'[0]')`},
		{name: "removing instance", query: `INSERT INTO instances (id, tenant_id, uuid, deployment_id, node_id, state, container_id, api_port, gp_uindexes) VALUES (9,1,'instance-active',8,7,'removing','workload',8000,'[0]')`},
		{name: "active deployment", query: `INSERT INTO deployments (id, tenant_id, owner_account_id, name, desired_state) VALUES (8,1,0,'chat','active')`},
		{name: "offline node unverified", query: `INSERT INTO nodes (id, uuid, name, state, token) VALUES (7,'node-7','node','offline','secret')`},
		{name: "unreleased reservation", query: `INSERT INTO cloud_resource_leases (id, provider_id, cloud_host_id, node_uuid, instance_uuid, resource_type, resource_id, amount, unit, state) VALUES (1,2,3,'node-7','instance-9','gpu','gpu-id',1,'card','release_pending')`},
		{name: "incomplete schema", query: `DROP TABLE instances`},
		{name: "unknown instance state", query: `INSERT INTO instances (id, tenant_id, uuid, deployment_id, node_id, state, container_id, api_port, gp_uindexes) VALUES (9,1,'instance-active',8,7,'future-state','workload',8000,'[0]')`},
		{name: "damaged database", breakDB: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			layout, db := serverChecklistFixture(t)
			if tc.query != "" {
				if _, err := db.Exec(tc.query); err != nil {
					t.Fatal(err)
				}
			}
			if tc.breakDB {
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(layout.DataDir, "gpuworks.db"), []byte("not sqlite"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			before := checklistTree(t, layout.Dir)
			raw, err := runChecklistFixture(t, layout, []string{"--yes", "--purge"})
			if err == nil || !strings.Contains(err.Error(), "--keep-resources") {
				t.Fatalf("resource gate bypassed: err=%v output=%s", err, raw)
			}
			if !strings.Contains(string(raw), `"success":false`) || !strings.Contains(string(raw), `"checklist":[`) {
				t.Fatalf("missing failure inventory: %s", raw)
			}
			if after := checklistTree(t, layout.Dir); !reflect.DeepEqual(before, after) {
				t.Fatalf("blocked uninstall changed files: before=%v after=%v", before, after)
			}
		})
	}
}

func checklistTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		value := info.Mode().String()
		if !entry.IsDir() {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			value += fmt.Sprintf("%x", sha256.Sum256(raw))
		}
		out[path] = value
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestUninstallCLIKeepResourcesRetainsEvidenceAfterPurge(t *testing.T) {
	layout, db := serverChecklistFixture(t)
	if _, err := db.Exec(`INSERT INTO instances (id, tenant_id, uuid, deployment_id, node_id, state, container_id, api_port, gp_uindexes) VALUES (9,1,'instance-kept',8,7,'running','workload-kept',8000,'[0]')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := runChecklistFixture(t, layout, []string{"--yes", "--purge", "--keep-resources"})
	if err != nil {
		t.Fatalf("explicit retention failed: %v %s", err, raw)
	}
	for _, fact := range []string{`"success":true`, `"keep_resources":true`, `instance-kept`, `workload-kept`, `"status":"blocked"`, `"id":"server.purge"`} {
		if !strings.Contains(string(raw), fact) {
			t.Errorf("lost retained-resource fact %q: %s", fact, raw)
		}
	}
	if _, err := os.Stat(layout.Binary()); !os.IsNotExist(err) {
		t.Fatalf("program remains: %v", err)
	}
	if _, err := os.Stat(layout.DataDir); !os.IsNotExist(err) {
		t.Fatalf("purge did not remove confirmed data directory: %v", err)
	}
}

func TestUninstallCLIEmptyInventoryCanRemoveComponent(t *testing.T) {
	layout, db := serverChecklistFixture(t)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := runChecklistFixture(t, layout, []string{"--yes"})
	if err != nil {
		t.Fatalf("empty inventory failed: %v %s", err, raw)
	}
	var result selfinstall.UninstallReport
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	expected := map[string]bool{"server.nodes": false, "server.deployments": false, "server.instances": false, "server.provider_instances": false, "server.cloud_leases": false}
	for _, item := range result.Checklist {
		if _, exists := expected[item.ID]; exists {
			if item.Status != "pass" {
				t.Fatalf("empty resource inventory not established: %+v", item)
			}
			expected[item.ID] = true
		}
	}
	for id, found := range expected {
		if !found {
			t.Fatalf("missing empty inventory check: %s", id)
		}
	}
	if _, err := os.Stat(filepath.Join(layout.DataDir, "gpuworks.db")); err != nil {
		t.Fatalf("ordinary uninstall removed DB: %v", err)
	}
}

type rejectUninstallPlan struct{}

func (rejectUninstallPlan) Write(raw []byte) (int, error) {
	if strings.Contains(string(raw), "installation:") {
		return 0, errors.New("plan output unavailable")
	}
	return len(raw), nil
}

func TestUninstallCLIStopsWhenCleanupPlanCannotBeDisplayed(t *testing.T) {
	layout, db := serverChecklistFixture(t)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	streams, _ := uninstallStreams("", false)
	streams.Out = rejectUninstallPlan{}
	err := runUninstallCLI(t.Context(), []string{"--dir", layout.Dir, "--yes"}, streams, func(ctx context.Context, _ selfinstall.Layout, req selfinstall.UninstallRequest, streams *selfinstall.IO) (selfinstall.UninstallReport, error) {
		return selfinstall.New(layout, selfinstall.Deps{Run: new(checklistRunner), Euid: func() int { return 1000 }}, streams).Uninstall(ctx, req, nil)
	})
	if err == nil || !strings.Contains(err.Error(), "plan") {
		t.Fatalf("output failure hidden: %v", err)
	}
	if _, err := os.Stat(layout.Binary()); err != nil {
		t.Fatalf("unreviewable plan removed binary: %v", err)
	}
	if _, err := os.Stat(layout.LockPath()); !os.IsNotExist(err) {
		t.Fatalf("output failure reached uninstall lock: %v", err)
	}
}

func TestUninstallCLIRechecksInventoryAfterConfirmation(t *testing.T) {
	layout, db := serverChecklistFixture(t)
	streams, out := uninstallStreams("", true)
	streams.In = &checklistConfirmation{Reader: strings.NewReader("yes\n"), beforeRead: func() {
		if _, err := db.Exec(`INSERT INTO instances (id, tenant_id, uuid, deployment_id, node_id, state, container_id, api_port, gp_uindexes) VALUES (15,1,'arrived-during-confirmation',8,7,'starting','new-workload',8001,'[1]')`); err != nil {
			t.Fatal(err)
		}
	}}
	err := runUninstallCLI(t.Context(), []string{"--dir", layout.Dir, "--purge=false"}, streams, func(ctx context.Context, _ selfinstall.Layout, req selfinstall.UninstallRequest, streams *selfinstall.IO) (selfinstall.UninstallReport, error) {
		return selfinstall.New(layout, selfinstall.Deps{Run: new(checklistRunner), Euid: func() int { return 1000 }}, streams).Uninstall(ctx, req, nil)
	})
	if err == nil || !strings.Contains(err.Error(), "--keep-resources") || !strings.Contains(out.String(), "arrived-during-confirmation") {
		t.Fatalf("confirmation race not caught: %v %s", err, out)
	}
	if _, err := os.Stat(layout.Binary()); err != nil {
		t.Fatalf("new workload lost control plane: %v", err)
	}
}

type checklistConfirmation struct {
	io.Reader
	beforeRead func()
}

func (r *checklistConfirmation) Read(buf []byte) (int, error) {
	if r.beforeRead != nil {
		r.beforeRead()
		r.beforeRead = nil
	}
	return r.Reader.Read(buf)
}

func TestUninstallCLICancelledConfirmationPreservesInstallation(t *testing.T) {
	layout, _ := serverChecklistFixture(t)
	before := checklistTree(t, layout.Dir)
	streams, _ := uninstallStreams("no\n", true)
	err := runUninstallCLI(t.Context(), []string{"--dir", layout.Dir, "--purge=false"}, streams, func(ctx context.Context, _ selfinstall.Layout, req selfinstall.UninstallRequest, streams *selfinstall.IO) (selfinstall.UninstallReport, error) {
		return selfinstall.New(layout, selfinstall.Deps{Run: new(checklistRunner)}, streams).Uninstall(ctx, req, nil)
	})
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("expected cancellation: %v", err)
	}
	if after := checklistTree(t, layout.Dir); !reflect.DeepEqual(before, after) {
		t.Fatal("cancelled confirmation changed installation")
	}
}

func TestUninstallCLIPrivateWALSnapshotIsRemovedAndDoesNotTouchSource(t *testing.T) {
	layout, db := serverChecklistFixture(t)
	if _, err := db.Exec(`INSERT INTO instances (id, tenant_id, uuid, deployment_id, node_id, state, container_id, api_port, gp_uindexes) VALUES (20,1,'only-in-WAL',8,7,'running','workload',8000,'[0]')`); err != nil {
		t.Fatal(err)
	}
	before := checklistTree(t, layout.Dir)
	snapshots := t.TempDir()
	t.Setenv("TMPDIR", snapshots)
	raw, err := runChecklistFixture(t, layout, []string{"--dry-run"})
	if err != nil || !strings.Contains(string(raw), "only-in-WAL") {
		t.Fatalf("lost WAL-only workload: %v %s", err, raw)
	}
	if after := checklistTree(t, layout.Dir); !reflect.DeepEqual(before, after) {
		t.Fatal("preview wrote installed DB/WAL/SHM, files or permissions")
	}
	entries, err := os.ReadDir(snapshots)
	if err != nil || len(entries) != 0 {
		t.Fatalf("private DB snapshot leaked: entries=%v err=%v", entries, err)
	}
}

func TestUninstallCLIDoesNotTreatRollbackTransactionAsEmptyInventory(t *testing.T) {
	layout, db := serverChecklistFixture(t)
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, query := range []string{`PRAGMA journal_mode=DELETE`, `PRAGMA cache_size=1`, `CREATE TABLE padding (payload blob)`} {
		if _, err := conn.ExecContext(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := conn.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO instances (id, tenant_id, uuid, deployment_id, node_id, state, container_id, api_port, gp_uindexes) VALUES (30,1,'not-committed',8,7,'running','workload',8000,'[0]')`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO padding VALUES (zeroblob(1048576))`); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(layout.DataDir, "gpuworks.db-journal")); err != nil {
		t.Fatalf("fixture did not create rollback journal: %v", err)
	}
	raw, err := runChecklistFixture(t, layout, []string{"--dry-run"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"id":"server.database","status":"unknown","code":"UNINSTALL_DATABASE_ROLLBACK_JOURNAL"`) {
		t.Fatalf("rollback journal treated as authoritative inventory, or not named as the reason: %s", raw)
	}
}

func TestUninstallCLISnapshotBudgetProducesUnknown(t *testing.T) {
	layout, db := serverChecklistFixture(t)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filepath.Join(layout.DataDir, "gpuworks.db"), 257<<20); err != nil {
		t.Fatal(err)
	}
	snapshots := t.TempDir()
	t.Setenv("TMPDIR", snapshots)
	raw, err := runChecklistFixture(t, layout, []string{"--dry-run"})
	if err != nil || !strings.Contains(string(raw), `"id":"server.database","status":"unknown","code":"UNINSTALL_DATABASE_TOO_LARGE","params":{"limit_mib":256,"size_mib":257}`) {
		t.Fatalf("snapshot size budget not enforced, or not named as the reason: %v %s", err, raw)
	}
	entries, err := os.ReadDir(snapshots)
	if err != nil || len(entries) != 0 {
		t.Fatalf("oversize snapshot leaked: entries=%v err=%v", entries, err)
	}
}

func TestUninstallCLIKeepResourcesDoesNotBypassPurgeOwnership(t *testing.T) {
	layout, _ := serverChecklistFixture(t)
	if err := serverconfig.Write(layout.ConfigPath(), serverconfig.File{DataDir: layout.Dir, Log: serverconfig.Log{File: layout.LogFile()}, Listen: checklistListen(t)}, 0600); err != nil {
		t.Fatal(err)
	}
	before := checklistTree(t, layout.Dir)
	raw, err := runChecklistFixture(t, layout, []string{"--yes", "--purge", "--keep-resources"})
	if err == nil || !strings.Contains(err.Error(), "refusing recursive cleanup") {
		t.Fatalf("retention bypassed unsafe directory guard: %v %s", err, raw)
	}
	if after := checklistTree(t, layout.Dir); !reflect.DeepEqual(before, after) {
		t.Fatal("unsafe purge changed installation despite ownership guard")
	}
}
