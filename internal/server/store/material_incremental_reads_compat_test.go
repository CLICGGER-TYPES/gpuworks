package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// buildPreMigrationSnapshot writes a SQLite database image on disk shaped like
// a cluster before the named post-v26.12 migrations ran:
//   - dropGeneration: drops cluster_identities.generation (pre-311)
//   - dropBatchSHA256: rebuilds batch_files without sha256 (pre-312)
//   - dropAdmissionMemberID: rebuilds cluster_admissions without member_id (pre-325)
//   - dropBatchSegments: drops batch_result_segments (pre-326)
func buildPreMigrationSnapshot(t *testing.T, opts struct {
	dropGeneration        bool
	dropBatchSHA256       bool
	dropAdmissionMemberID bool
	dropBatchSegments     bool
	maxMigration          int
}) (imagePath, clusterID, seedKey, peerKey string) {
	t.Helper()
	imagePath = filepath.Join(t.TempDir(), "snapshot.db")
	st, err := Open(imagePath, bus.New())
	if err != nil {
		t.Fatalf("open base store: %v", err)
	}
	ctx := t.Context()
	clusterID = strings.Repeat("a", 32)
	caFP := strings.Repeat("b", 64)
	seedKey = strings.Repeat("1", 64)
	peerKey = strings.Repeat("2", 64)
	if _, err := st.InitializeClusterIdentity(ctx, ClusterIdentity{
		ClusterID:     clusterID,
		CAFingerprint: caFP,
		Protocol:      ClusterProtocolVersion,
	}); err != nil {
		t.Fatalf("init cluster identity: %v", err)
	}
	if _, err := st.InitializeClusterSeedAdmission(ctx, clusterID, seedKey, "127.0.0.1:9001"); err != nil {
		t.Fatalf("init seed admission: %v", err)
	}
	if err := st.db.Create(&ClusterAdmission{
		KeyFingerprint: peerKey,
		InvitationHash: strings.Repeat("3", 64),
		Address:        "127.0.0.1:9002",
		AdmittedAt:     time.Now().UTC(),
	}).Error; err != nil {
		t.Fatalf("insert peer admission: %v", err)
	}

	now := time.Now().UTC()
	if err := st.db.Create(&Image{
		ImageRef:          "example.com/offline:v1",
		OfflineBlobPath:   "offline.tar",
		OfflineBlobSHA256: strings.Repeat("c", 64),
		OfflineBlobBytes:  128,
		CreatedAt:         now,
		UpdatedAt:         now,
	}).Error; err != nil {
		t.Fatalf("insert offline image: %v", err)
	}
	if err := st.db.Create(&Model{
		Source:    "local",
		SourceID:  "demo/model",
		LogoPath:  strings.Repeat("d", 64) + ".png",
		CreatedAt: now,
		UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("insert model logo: %v", err)
	}
	if err := st.db.Create(&BatchFile{
		ID:        "file-000000000000000000000001",
		TenantID:  DefaultTenantID,
		Purpose:   BatchFilePurposeInput,
		Filename:  "in.jsonl",
		Bytes:     42,
		Lines:     1,
		SHA256:    strings.Repeat("e", 64),
		CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("insert batch file: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close base store: %v", err)
	}

	raw, err := gorm.Open(sqlite.Open(imagePath), &gorm.Config{})
	if err != nil {
		t.Fatalf("open raw snapshot: %v", err)
	}
	sqlDB, err := raw.DB()
	if err != nil {
		t.Fatalf("raw sql.DB: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	for _, spec := range materialWantedIndexes {
		if err := raw.Exec("DROP INDEX IF EXISTS " + spec.name).Error; err != nil {
			t.Fatalf("drop index %s: %v", spec.name, err)
		}
	}
	if opts.dropGeneration {
		if err := raw.Exec("ALTER TABLE cluster_identities DROP COLUMN generation").Error; err != nil {
			t.Fatalf("drop cluster_identities.generation: %v", err)
		}
	}
	if opts.dropBatchSHA256 {
		if err := raw.Exec("ALTER TABLE batch_files DROP COLUMN sha256").Error; err != nil {
			t.Fatalf("drop batch_files.sha256: %v", err)
		}
	}
	if opts.dropAdmissionMemberID {
		if err := raw.Exec("DROP INDEX IF EXISTS idx_cluster_admission_member_id").Error; err != nil {
			t.Fatalf("drop idx_cluster_admission_member_id: %v", err)
		}
		if err := raw.Exec("ALTER TABLE cluster_admissions DROP COLUMN member_id").Error; err != nil {
			t.Fatalf("drop cluster_admissions.member_id: %v", err)
		}
	}
	if opts.dropBatchSegments {
		if err := raw.Exec("DROP TABLE batch_result_segments").Error; err != nil {
			t.Fatalf("drop batch_result_segments: %v", err)
		}
	}
	if opts.maxMigration > 0 {
		if err := raw.Exec("DELETE FROM schema_migrations WHERE version > ?", opts.maxMigration).Error; err != nil {
			t.Fatalf("trim schema_migrations: %v", err)
		}
	}
	// Checkpoint WAL so the image is a standalone file like a dqlite snapshot.
	if err := raw.Exec("PRAGMA wal_checkpoint(TRUNCATE)").Error; err != nil {
		t.Fatalf("wal_checkpoint: %v", err)
	}
	return imagePath, clusterID, seedKey, peerKey
}

// GWKS-452: pre-upgrade backups open a database snapshot taken before
// migrations 312 (batch_files.sha256) and 326 (batch_result_segments) ran.
// Material reads must degrade cleanly to empty for absent columns/tables while
// still reading every material table and admission row that exists.
func TestMaterialReadsOnPreMigration312Snapshot(t *testing.T) {
	imagePath, clusterID, seedKey, peerKey := buildPreMigrationSnapshot(t, struct {
		dropGeneration        bool
		dropBatchSHA256       bool
		dropAdmissionMemberID bool
		dropBatchSegments     bool
		maxMigration          int
	}{
		dropGeneration:        true,
		dropBatchSHA256:       true,
		dropAdmissionMemberID: true,
		dropBatchSegments:     true,
		maxMigration:          310,
	})

	ctx := t.Context()
	st, err := OpenDatabaseImage(ctx, imagePath)
	if err != nil {
		t.Fatalf("OpenDatabaseImage: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, err := st.ClusterIdentity(ctx); err != nil {
		t.Fatalf("ClusterIdentity on pre-311 snapshot: %v", err)
	}
	admissions, err := st.ClusterTransportAdmissions(ctx, clusterID)
	if err != nil {
		t.Fatalf("ClusterTransportAdmissions on pre-325 snapshot: %v", err)
	}
	bound, err := BindClusterMembersDetailed([]cluster.Member{
		{ID: 1, Address: "127.0.0.1:9001", Role: "voter"},
		{ID: 2, Address: "127.0.0.1:9002", Role: "voter"},
	}, admissions)
	if err != nil {
		t.Fatalf("BindClusterMembersDetailed on pre-325 admissions: %v", err)
	}
	if len(bound.Bound) != 2 || bound.Bound[0].KeyFingerprint != seedKey || bound.Bound[1].KeyFingerprint != peerKey {
		t.Fatalf("bound = %+v, want both members bound by address fallback", bound.Bound)
	}

	batchDigests, err := st.BatchFileDigestsAcrossTenants(ctx)
	if err != nil {
		t.Fatalf("BatchFileDigestsAcrossTenants on pre-312 snapshot: %v", err)
	}
	if len(batchDigests) != 0 {
		t.Fatalf("BatchFileDigestsAcrossTenants = %+v, want empty", batchDigests)
	}
	batchRows, batchWM, batchFull, err := st.BatchFileRowsSince(ctx, MaterialBatchWatermark{})
	if err != nil {
		t.Fatalf("BatchFileRowsSince on pre-312 snapshot: %v", err)
	}
	if len(batchRows) != 0 || batchWM.MaxRowID != 0 || !batchFull {
		t.Fatalf("BatchFileRowsSince = (%+v, %+v, %v), want empty full read", batchRows, batchWM, batchFull)
	}

	segments, err := st.BatchResultSegmentRows(ctx)
	if err != nil {
		t.Fatalf("BatchResultSegmentRows on pre-326 snapshot: %v", err)
	}
	if len(segments) != 0 {
		t.Fatalf("BatchResultSegmentRows = %+v, want empty", segments)
	}
	segRows, segWM, segFull, err := st.BatchResultSegmentRowsSince(ctx, MaterialBatchWatermark{})
	if err != nil {
		t.Fatalf("BatchResultSegmentRowsSince on pre-326 snapshot: %v", err)
	}
	if len(segRows) != 0 || segWM.MaxRowID != 0 || !segFull {
		t.Fatalf("BatchResultSegmentRowsSince = (%+v, %+v, %v), want empty full read", segRows, segWM, segFull)
	}

	counts, err := st.MaterialTableCounts(ctx)
	if err != nil {
		t.Fatalf("MaterialTableCounts on pre-312 snapshot: %v", err)
	}
	if counts.Images != 1 || counts.Logos != 1 || counts.BatchFiles != 0 || counts.BatchFilesTotal != 1 || counts.BatchResultSegments != 0 {
		t.Fatalf("MaterialTableCounts = %+v, want Images=1 Logos=1 BatchFiles=0 BatchFilesTotal=1 BatchResultSegments=0", counts)
	}

	images, err := st.OfflineImageBlobRows(ctx)
	if err != nil || len(images) != 1 || images[0].OfflineBlobPath != "offline.tar" {
		t.Fatalf("OfflineImageBlobRows = %+v, %v", images, err)
	}
	logos, err := st.ModelLogoRows(ctx)
	if err != nil || len(logos) != 1 {
		t.Fatalf("ModelLogoRows = %+v, %v", logos, err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.MaterialTableCounts(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("MaterialTableCounts(canceled) = %v, want context.Canceled", err)
	}
	if _, _, _, err := st.BatchFileRowsSince(canceled, MaterialBatchWatermark{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("BatchFileRowsSince(canceled) = %v, want context.Canceled", err)
	}
	if _, _, _, err := st.BatchResultSegmentRowsSince(canceled, MaterialBatchWatermark{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("BatchResultSegmentRowsSince(canceled) = %v, want context.Canceled", err)
	}
}

// A snapshot between migrations 312 and 325 already has batch_files.sha256
// while still lacking batch_result_segments and cluster_admissions.member_id.
// Batch file digests must be returned as normal while segment reads degrade to
// empty.
func TestMaterialReadsOnMigration312To325Snapshot(t *testing.T) {
	imagePath, _, _, _ := buildPreMigrationSnapshot(t, struct {
		dropGeneration        bool
		dropBatchSHA256       bool
		dropAdmissionMemberID bool
		dropBatchSegments     bool
		maxMigration          int
	}{
		dropAdmissionMemberID: true,
		dropBatchSegments:     true,
		maxMigration:          324,
	})

	ctx := t.Context()
	st, err := OpenDatabaseImage(ctx, imagePath)
	if err != nil {
		t.Fatalf("OpenDatabaseImage: %v", err)
	}
	defer func() { _ = st.Close() }()

	batchDigests, err := st.BatchFileDigestsAcrossTenants(ctx)
	if err != nil {
		t.Fatalf("BatchFileDigestsAcrossTenants: %v", err)
	}
	if len(batchDigests) != 1 || batchDigests[0].ID != "file-000000000000000000000001" || batchDigests[0].SHA256 != strings.Repeat("e", 64) {
		t.Fatalf("BatchFileDigestsAcrossTenants = %+v, want 1 seeded digest", batchDigests)
	}
	segments, err := st.BatchResultSegmentRows(ctx)
	if err != nil || len(segments) != 0 {
		t.Fatalf("BatchResultSegmentRows = %+v, %v, want empty nil", segments, err)
	}
	counts, err := st.MaterialTableCounts(ctx)
	if err != nil {
		t.Fatalf("MaterialTableCounts: %v", err)
	}
	if counts.BatchFiles != 1 || counts.BatchFilesTotal != 1 || counts.BatchResultSegments != 0 {
		t.Fatalf("MaterialTableCounts = %+v, want BatchFiles=1 BatchFilesTotal=1 BatchResultSegments=0", counts)
	}
}

// Absent post-v26.12 schema additions must not be latched false: once
// migrations 312 and 326 run on the same Store, subsequent reads must see the
// new column and table immediately.
func TestMaterialReadsDetectSchemaAddedInPlace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upgrade.db")
	st, err := Open(path, bus.New())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()
	ctx := t.Context()

	if err := st.db.Exec("DROP INDEX IF EXISTS idx_batch_files_material_id").Error; err != nil {
		t.Fatalf("drop batch_files partial index: %v", err)
	}
	if err := st.db.Exec("ALTER TABLE batch_files DROP COLUMN sha256").Error; err != nil {
		t.Fatalf("drop batch_files.sha256: %v", err)
	}
	if err := st.db.Exec("DROP TABLE batch_result_segments").Error; err != nil {
		t.Fatalf("drop batch_result_segments: %v", err)
	}

	if rows, err := st.BatchFileDigestsAcrossTenants(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("before migration 312: %+v, %v", rows, err)
	}
	if rows, err := st.BatchResultSegmentRows(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("before migration 326: %+v, %v", rows, err)
	}

	if err := addBatchFileSHA256(uncheckedDB(st.db)); err != nil {
		t.Fatalf("addBatchFileSHA256: %v", err)
	}
	if err := createBatchResultSegments(uncheckedDB(st.db)); err != nil {
		t.Fatalf("createBatchResultSegments: %v", err)
	}
	now := time.Now().UTC()
	if err := st.db.Create(&BatchFile{
		ID:        "file-000000000000000000000099",
		TenantID:  DefaultTenantID,
		Purpose:   BatchFilePurposeInput,
		Filename:  "after.jsonl",
		Bytes:     99,
		Lines:     1,
		SHA256:    strings.Repeat("f", 64),
		CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("insert batch file after migration: %v", err)
	}
	if err := st.db.Create(&BatchResultSegment{
		BatchID: "batch_1",
		Seq:     1,
		SHA256:  strings.Repeat("9", 64),
		Bytes:   12,
	}).Error; err != nil {
		t.Fatalf("insert batch result segment after migration: %v", err)
	}

	files, err := st.BatchFileDigestsAcrossTenants(ctx)
	if err != nil || len(files) != 1 || files[0].ID != "file-000000000000000000000099" {
		t.Fatalf("after migration 312: %+v, %v", files, err)
	}
	segs, err := st.BatchResultSegmentRows(ctx)
	if err != nil || len(segs) != 1 || segs[0].BatchID != "batch_1" {
		t.Fatalf("after migration 326: %+v, %v", segs, err)
	}
}
