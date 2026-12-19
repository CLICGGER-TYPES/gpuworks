package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/obsreplica"
	"gpuworks.ai/gpuworks/internal/server/statsdb"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
	"gpuworks.ai/gpuworks/internal/server/uxstore"
	"gpuworks.ai/gpuworks/internal/sqliteutil"
)

func TestClusterBackupArchiveV1AndV2Compatibility(t *testing.T) {
	// 1. Format 1 archive (no observability entries) inspects cleanly.
	_, v1Manifest, v1Entries := backupFixture(t)
	v1Manifest.Format = 1
	v1Dest := filepath.Join(t.TempDir(), "cluster-backup-20261122T030405Z.tar")
	if _, err := writeClusterBackupArchive(v1Dest, v1Manifest, v1Entries); err != nil {
		t.Fatal(err)
	}
	v1Got, err := InspectClusterBackup(v1Dest)
	if err != nil {
		t.Fatalf("InspectClusterBackup(v1) failed: %v", err)
	}
	if v1Got.Manifest.Format != 1 || len(v1Got.Manifest.MissingObservability) != 0 {
		t.Fatalf("v1 manifest = %+v", v1Got.Manifest)
	}

	// Format 1 archive carrying MissingObservability is rejected.
	badV1 := v1Manifest
	badV1.MissingObservability = []ClusterBackupMissingObservability{{
		MemberID: 2, Store: obsreplica.StoreLogs, Code: messages.ErrorClusterBackupObservabilityPeerUnavailable,
	}}
	if err := validateClusterBackupManifest(badV1); !errors.Is(err, ErrClusterBackupInvalid) {
		t.Fatalf("v1 with missing_observability = %v, want ErrClusterBackupInvalid", err)
	}

	// 2. Format 2 archive with observability files and MissingObservability inspects cleanly.
	dataDir, v2Manifest, v2Entries := backupFixture(t)
	v2Manifest.Format = ClusterBackupFormat
	obsFile := filepath.Join(dataDir, "snap-metrics.db")
	if err := os.WriteFile(obsFile, []byte("SQLite format 3\x00metrics-snap"), 0o600); err != nil {
		t.Fatal(err)
	}
	v2Entries = append(v2Entries, clusterBackupEntry{
		name: clusterBackupObservabilityName(1, "metrics.db"),
		path: obsFile,
	})
	v2Manifest.MissingObservability = []ClusterBackupMissingObservability{
		{MemberID: 2, Store: obsreplica.StoreLogs, Code: messages.ErrorClusterBackupObservabilityOverCap},
		{MemberID: 3, Store: obsreplica.StoreMetrics, Code: messages.ErrorClusterBackupObservabilityPeerUnavailable},
	}
	v2Dest := filepath.Join(t.TempDir(), "cluster-backup-20261122T030406Z.tar")
	if _, err := writeClusterBackupArchive(v2Dest, v2Manifest, v2Entries); err != nil {
		t.Fatal(err)
	}
	v2Got, err := InspectClusterBackup(v2Dest)
	if err != nil {
		t.Fatalf("InspectClusterBackup(v2) failed: %v", err)
	}
	if v2Got.Manifest.Format != 2 || len(v2Got.Manifest.MissingObservability) != 2 {
		t.Fatalf("v2 manifest = %+v", v2Got.Manifest)
	}

	// 3. Invalid observability archive names and invalid missing codes are rejected.
	for _, badName := range []string{
		"observability/member-0/metrics.db",
		"observability/member-01/metrics.db",
		"observability/member-1/other.db",
		"observability/member-1/sub/metrics.db",
		"observability/stats.db",
	} {
		if validClusterBackupName(badName) {
			t.Errorf("validClusterBackupName(%q) = true, want false", badName)
		}
	}
	badCode := v2Got.Manifest
	badCode.MissingObservability = []ClusterBackupMissingObservability{{MemberID: 2, Store: "logs", Code: "UNKNOWN_CODE"}}
	if err := validateClusterBackupManifest(badCode); !errors.Is(err, ErrClusterBackupInvalid) {
		t.Fatalf("invalid missing code err = %v, want ErrClusterBackupInvalid", err)
	}
	dupMissing := v2Got.Manifest
	dupMissing.MissingObservability = []ClusterBackupMissingObservability{
		{MemberID: 2, Store: "logs", Code: messages.ErrorClusterBackupObservabilityOverCap},
		{MemberID: 2, Store: "logs", Code: messages.ErrorClusterBackupObservabilityOverCap},
	}
	if err := validateClusterBackupManifest(dupMissing); !errors.Is(err, ErrClusterBackupInvalid) {
		t.Fatalf("duplicate missing err = %v, want ErrClusterBackupInvalid", err)
	}
	futureFormat := v2Got.Manifest
	futureFormat.Format = ClusterBackupFormat + 1
	if err := validateClusterBackupManifest(futureFormat); !errors.Is(err, ErrClusterBackupInvalid) {
		t.Fatalf("future format err = %v, want ErrClusterBackupInvalid", err)
	}
}

func TestReadyDataFilesChecksReplicaUXTenancyAndIDSequences(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	mainDB := openMainStore(t, filepath.Join(dataDir, "gpuworks.db"))
	t.Cleanup(func() { _ = mainDB.Close() })

	now := time.Now().UTC()
	ux, err := uxstore.Open(filepath.Join(dataDir, "ux.db"), uxstore.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ux.Close() })

	st, err := statsdb.Open(filepath.Join(dataDir, "stats.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Create a restored replica ux.db for member 2 with high deployment/api_key/user IDs.
	origin2Dir := obsreplica.OriginDir(dataDir, 2)
	if err := os.MkdirAll(origin2Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	rep2, err := uxstore.Open(filepath.Join(origin2Dir, "ux.db"), uxstore.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	rep2.Observe(uxrecord.Request{
		ID:           "rep2-req",
		DeploymentID: 150,
		APIKeyID:     88,
		UserID:       44,
		ReceivedMS:   now.UnixMilli(),
		Status:       200,
		EndMS:        100,
		Weight:       1,
	})
	if err := rep2.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := rep2.Close(); err != nil {
		t.Fatal(err)
	}

	pool := obsreplica.NewPool(dataDir)
	t.Cleanup(func() { _ = pool.Close() })

	replicaUX, err := replicaUXDataFiles(pool)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	raise, err := readyDataFiles(ctx, mainDB, log, dataFile{"ux.db", ux}, dataFile{"stats.db", st}, replicaUX)
	if err != nil {
		t.Fatalf("readyDataFiles with replica ux.db failed: %v", err)
	}

	// Verify ID sequences in mainDB were raised to at least the replica's IDs.
	created, err := mainDB.CreateTenant(ctx, store.NewTenant{
		Slug: "obs-replica-test", Name: "Obs Replica Test",
		Admin: &store.NewTenantAdmin{Username: "obs-admin", Password: "obs-test-password-2026-long"},
	}, func() *store.TenantLimit { return nil })
	if err != nil {
		t.Fatal(err)
	}
	dep, err := mainDB.InTenant(created.Tenant.ID).CreateDeploymentWithRequirements(&store.Deployment{
		Name: "post-restore-dep", ServedName: "post-restore-dep", OwnerAccountID: created.Admin.ID,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if dep.ID <= 150 {
		t.Fatalf("next deployment ID = %d, want > 150 (raised from obs-replicas/2/ux.db)", dep.ID)
	}

	// Raising tenancy via the returned closure updates obs-replicas/2/ux.db as well.
	if err := raise(store.TenancyMarkerVersion); err != nil {
		t.Fatalf("raise tenancy failed: %v", err)
	}
	uxFiles, err := pool.UXFiles()
	if err != nil || len(uxFiles) != 1 {
		t.Fatalf("pool.UXFiles() = %+v, %v", uxFiles, err)
	}
	if got, err := uxFiles[0].Tenancy(); err != nil || got != sqliteutil.SecondTenantTenancy {
		t.Fatalf("replica ux.db tenancy = %d, %v; want %d", got, err, sqliteutil.SecondTenantTenancy)
	}

	// Now simulate a DB at tenancy version 1 beside the replica at version 2 -> refused with DATA_FILE_AHEAD_OF_DATABASE!
	freshDB := openMainStore(t, filepath.Join(t.TempDir(), "fresh.db"))
	t.Cleanup(func() { _ = freshDB.Close() })
	_, err = readyDataFiles(ctx, freshDB, log, replicaUX)
	var prodErr *messages.ProductError
	if !errors.As(err, &prodErr) || prodErr.Code() != messages.ErrorDataFileAheadOfDatabase {
		t.Fatalf("replica ahead of db err = %v, want %s", err, messages.ErrorDataFileAheadOfDatabase)
	}
	if prodErr.Params()["file"] != "obs-replicas/2/ux.db" {
		t.Fatalf("refusal file param = %v, want obs-replicas/2/ux.db", prodErr.Params()["file"])
	}

	// Regression: if retention GC removes an expired replica ux.db later,
	// invoking the saved raise(version) closure remains race-free and succeeds.
	expiredDir := t.TempDir()
	expiredOriginDir := obsreplica.OriginDir(expiredDir, 3)
	if err := os.MkdirAll(expiredOriginDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldTime := now.Add(-10 * 24 * time.Hour)
	expUX, err := uxstore.Open(filepath.Join(expiredOriginDir, "ux.db"), uxstore.Options{Now: func() time.Time { return oldTime }})
	if err != nil {
		t.Fatal(err)
	}
	expUX.Observe(uxrecord.Request{ID: "old-req", DeploymentID: 5, ReceivedMS: oldTime.UnixMilli(), Status: 200, EndMS: 10, Weight: 1})
	if err := expUX.Sync(); err != nil {
		t.Fatal(err)
	}
	_ = expUX.Close()
	expPool := obsreplica.NewPool(expiredDir)
	t.Cleanup(func() { _ = expPool.Close() })
	expReplicaUX, err := replicaUXDataFiles(expPool)
	if err != nil {
		t.Fatal(err)
	}
	expRaise, err := readyDataFiles(ctx, mainDB, log, dataFile{"ux.db", ux}, dataFile{"stats.db", st}, expReplicaUX)
	if err != nil {
		t.Fatalf("readyDataFiles(expired) failed: %v", err)
	}
	if err := expPool.Retain(ctx, obsreplica.RetentionPolicy{RequestMaxAge: 24 * time.Hour, RequestMaxBytes: 1 << 30}); err != nil {
		t.Fatalf("expPool.Retain failed: %v", err)
	}
	if _, err := os.Stat(expiredOriginDir); !os.IsNotExist(err) {
		t.Fatalf("expected expired origin dir to be removed, stat err = %v", err)
	}
	if err := expRaise(store.TenancyMarkerVersion); err != nil {
		t.Fatalf("raise after replica retention GC failed: %v", err)
	}
}
