package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// ErrRestoreImageSchema reports a database image this executable cannot
// restore: its migration markers are not all of the executable's own list.
var ErrRestoreImageSchema = errors.New("database image has a schema this executable does not know")

// ImageMigrationVersions returns the migration markers of a database image,
// in order. It reads the file and changes nothing.
func ImageMigrationVersions(ctx context.Context, imagePath string) ([]int, error) {
	source, err := openRestoreImage(ctx, imagePath)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	markers, err := imageMigrationMarkers(ctx, source)
	if err != nil {
		return nil, err
	}
	versions := make([]int, len(markers))
	for i, marker := range markers {
		versions[i] = marker.Version
	}
	return versions, nil
}

// ImageExtensionMigrationVersions returns the applied steps of every
// extension namespace in a database image. An image no extension has been
// opened with has none.
func ImageExtensionMigrationVersions(ctx context.Context, imagePath string) (map[string][]int, error) {
	source, err := openRestoreImage(ctx, imagePath)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	var table string
	err = source.QueryRowContext(ctx, "SELECT name FROM sqlite_schema WHERE type = 'table' AND name = 'namespace_migrations'").Scan(&table)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := source.QueryContext(ctx, "SELECT namespace, version FROM namespace_migrations ORDER BY namespace, version")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	versions := make(map[string][]int)
	for rows.Next() {
		var namespace string
		var version int
		if err := rows.Scan(&namespace, &version); err != nil {
			return nil, err
		}
		versions[namespace] = append(versions[namespace], version)
	}
	return versions, rows.Err()
}

// OpenDatabaseImage reads a database image as a Store, the way a cluster
// backup checks what the image names before archiving it: the file is opened
// read-only and kept as it is, and no migration, seeding or recovery runs.
// Only reads succeed. The caller closes the Store.
func OpenDatabaseImage(ctx context.Context, imagePath string) (*Store, error) {
	normal, err := openRestoreImage(ctx, imagePath)
	if err != nil {
		return nil, err
	}
	scheduling, err := openRestoreImage(ctx, imagePath)
	if err != nil {
		return nil, errors.Join(err, normal.Close())
	}
	st, err := OpenReplicated(ctx, normal, scheduling, bus.New(), RuntimeBackend{})
	if err != nil {
		return nil, errors.Join(err, normal.Close(), scheduling.Close())
	}
	return st, nil
}

func openRestoreImage(ctx context.Context, imagePath string) (*sql.DB, error) {
	imagePath, err := filepath.Abs(imagePath)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(imagePath)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("database image must be a regular file")
	}
	// The image is a closed file of a backup: nothing writes it, and it has
	// no write-ahead log beside it although its header names that mode.
	return openSQLiteImportReader(ctx, imagePath, true)
}

func imageMigrationMarkers(ctx context.Context, source *sql.DB) ([]markerKey, error) {
	rows, err := source.QueryContext(ctx, "SELECT version, name FROM schema_migrations ORDER BY version")
	if err != nil {
		return nil, fmt.Errorf("%w: read migration markers: %w", ErrRestoreImageSchema, err)
	}
	defer rows.Close()
	var markers []markerKey
	for rows.Next() {
		var marker markerKey
		if err := rows.Scan(&marker.Version, &marker.Name); err != nil {
			return nil, err
		}
		markers = append(markers, marker)
	}
	return markers, rows.Err()
}

// validateRestoreImageMigrations accepts the markers of any part of this
// executable's list: an image of an earlier release is restored as it is,
// on its own schema, and upgraded afterwards like the cluster it came from.
// The part need not be a prefix: a release without a migration merged out of
// numbering order records the higher ones only (GWKS-940). Markers this
// executable does not know, or knows under another name, are refused.
func validateRestoreImageMigrations(ctx context.Context, source *sql.DB) error {
	if err := checkSourceAuditMarker(ctx, source, false); err != nil {
		return err
	}
	applied, err := imageMigrationMarkers(ctx, source)
	if err != nil {
		return err
	}
	known := coreMigrations(false)
	if len(applied) == 0 || len(applied) > len(known) {
		return fmt.Errorf("%w: %d markers, this executable knows %d", ErrRestoreImageSchema, len(applied), len(known))
	}
	if _, err := missingMarkers(applied, listMarkers(known)); err != nil {
		return fmt.Errorf("%w: %w", ErrRestoreImageSchema, err)
	}
	return nil
}

// RestoreDatabaseImage loads a database image into this store's empty
// database in one transaction: every table, row, index and sequence of the
// image, and nothing else. The image keeps its own schema; no migration runs
// here, so an image of an earlier release yields a database that release
// opens. The caller keeps the target out of service and supplies the
// encryption material the image was written with.
func (s *Store) RestoreDatabaseImage(ctx context.Context, imagePath string) error {
	if s == nil || s.db == nil {
		return errors.New("a database image is restored into an open store")
	}
	source, err := openRestoreImage(ctx, imagePath)
	if err != nil {
		return fmt.Errorf("database image: %w", err)
	}
	defer source.Close()
	schema, err := inspectSQLiteSource(ctx, source, validateRestoreImageMigrations)
	if err != nil {
		return fmt.Errorf("database image: %w", err)
	}
	target := s.db
	if s.schedulingDB != nil {
		target = s.schedulingDB
	}
	// The target is empty: it has no admission table to read until the image
	// is in it. The caller keeps it out of service.
	if err := importSQLiteSnapshot(withoutWriterGuard(ctx), target, source, schema); err != nil {
		return fmt.Errorf("restore database image: %w", err)
	}
	return nil
}

// RevokeOtherClusterAdmissions revokes every admission except key's, for a
// database restored onto one member: the other members of the image are not
// members of the restored cluster until they join it again. It returns the
// addresses revoked now, and every revoked key the database then holds, in
// order: the restored member's first transport policy has to name them, since
// a running member never adds a revocation to its own policy. key must hold
// an admission that is not revoked.
//
// The restored member is the seed of the restored cluster: it starts without
// a join directory, and an established member without one qualifies only
// with the seed admission. When key was admitted by an invitation, its
// admission takes the seed's empty invitation hash and the previous seed's
// tombstone takes key's invitation hash, so the database still holds exactly
// one seed and that invitation stays spent. The tombstone's hash only holds
// the unique slot: it does not record which invitation that member used, so
// nothing may read it as an audit fact.
func (s *Store) RevokeOtherClusterAdmissions(ctx context.Context, clusterID, key string) (addresses, revokedKeys []string, err error) {
	addresses, revokedKeys, _, err = s.takeRestoredImage(ctx, clusterID, key, nil, 0)
	return addresses, revokedKeys, err
}

// TakeRestoredImage makes a restored database the database of the one member
// it was restored onto, in one transaction: it revokes the other admissions,
// as RevokeOtherClusterAdmissions does, and replaces the image's material
// index, receipts and manifest pointers with material, the copies this
// member holds. It is for the private database of an offline restore only:
// the material write shares the membership transaction, which the writer
// guard does not check, because no member serves from that database yet.
//
// The same transaction writes the restored cluster's generation: the
// image's generation plus one, or generationAtLeast when that is higher
// (docs/adr/0137-membership-and-cluster-generation.md). It returns the
// generation written, or 0 when the image's schema predates the column and
// none was written.
func (s *Store) TakeRestoredImage(ctx context.Context, clusterID, key string, material RestoredMaterialIndex, generationAtLeast uint64) (addresses, revokedKeys []string, generation uint64, err error) {
	return s.takeRestoredImage(ctx, clusterID, key, &material, generationAtLeast)
}

func (s *Store) takeRestoredImage(ctx context.Context, clusterID, key string, material *RestoredMaterialIndex, generationAtLeast uint64) (addresses, revokedKeys []string, generation uint64, err error) {
	if !validClusterDigest(key, 32) {
		return nil, nil, 0, ErrClusterAdmissionRejected
	}
	var replicas []MaterialReplica
	if material != nil {
		if replicas, err = material.rows(time.Now().UTC()); err != nil {
			return nil, nil, 0, err
		}
	}
	err = s.membershipWriteTransaction(ctx, func(tx *gorm.DB) error {
		addresses, revokedKeys, generation = nil, nil, 0
		if err := requireClusterIdentity(tx, clusterID); err != nil {
			return err
		}
		if material != nil {
			var err error
			if generation, err = advanceClusterGeneration(tx, generationAtLeast); err != nil {
				return err
			}
		}
		if material != nil {
			if err := replaceRestoredMaterialIndex(tx, replicas); err != nil {
				return err
			}
		}
		var admissions []ClusterAdmission
		if err := tx.Order("key_fingerprint").Find(&admissions).Error; err != nil {
			return err
		}
		var kept *ClusterAdmission
		now := tx.NowFunc().UTC()
		for i, admission := range admissions {
			switch {
			case admission.RevokedAt != nil:
				revokedKeys = append(revokedKeys, admission.KeyFingerprint)
				continue
			case admission.KeyFingerprint == key:
				kept = &admissions[i]
				continue
			}
			result := tx.Model(&ClusterAdmission{}).Where("key_fingerprint = ? AND revoked_at IS NULL", admission.KeyFingerprint).UpdateColumn("revoked_at", now)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return ErrClusterAdmissionRejected
			}
			addresses = append(addresses, admission.Address)
			revokedKeys = append(revokedKeys, admission.KeyFingerprint)
		}
		if kept == nil {
			return fmt.Errorf("%w: the restoring member holds no admission in the image", ErrClusterAdmissionRejected)
		}
		// ADR 0137 decision 19: clear member_id on every revoked admission
		// before writing the restored member's BootstrapID on the kept row, so
		// restoring onto a non-seed member never collides with the old seed's
		// unique partial index on member_id <> 0.
		if tx.Migrator().HasColumn("cluster_admissions", "member_id") {
			if err := tx.Model(&ClusterAdmission{}).Where("key_fingerprint <> ? AND member_id <> 0", kept.KeyFingerprint).UpdateColumn("member_id", int64(0)).Error; err != nil {
				return err
			}
			if material != nil && material.MemberID != 0 {
				if err := tx.Model(&ClusterAdmission{}).Where("key_fingerprint = ?", kept.KeyFingerprint).UpdateColumn("member_id", int64(material.MemberID)).Error; err != nil {
					return err
				}
			}
		}
		seeded, err := takeClusterSeedAdmission(tx, *kept)
		if err != nil {
			return err
		}
		if len(addresses) == 0 && !seeded {
			return nil
		}
		return advanceClusterAuthorization(tx)
	})
	if err != nil {
		return nil, nil, 0, err
	}
	sort.Strings(addresses)
	return addresses, revokedKeys, generation, nil
}

// advanceClusterGeneration writes the restored cluster's generation: one
// above the image's, or atLeast when that is higher. An image whose schema
// predates the generation column gets none, and 0 is returned: its cluster
// runs without a generation until it is upgraded and backed up again.
func advanceClusterGeneration(tx *gorm.DB, atLeast uint64) (uint64, error) {
	current, present, err := clusterGeneration(tx)
	if err != nil || !present {
		return 0, err
	}
	if current >= math.MaxInt64 {
		return 0, errors.New("the image's cluster generation cannot be raised")
	}
	next := max(current+1, atLeast)
	if next > math.MaxInt64 {
		next = math.MaxInt64
	}
	result := tx.Exec("UPDATE cluster_identities SET generation = ? WHERE id = 1", next)
	if result.Error != nil {
		return 0, result.Error
	}
	if result.RowsAffected != 1 {
		return 0, ErrClusterNotInitialized
	}
	return next, nil
}

// takeClusterSeedAdmission gives kept, an admission that is not revoked, the
// seed's empty invitation hash. The previous seed, already revoked by the
// caller, keeps a tombstone under kept's invitation hash. It reports whether
// it changed anything; a kept seed is left as it is.
func takeClusterSeedAdmission(tx *gorm.DB, kept ClusterAdmission) (bool, error) {
	if kept.InvitationHash == "" {
		return false, nil
	}
	var seed ClusterAdmission
	err := tx.Where("invitation_hash = ?", "").First(&seed).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		seed = ClusterAdmission{}
	case err != nil:
		return false, err
	case seed.RevokedAt == nil:
		return false, ErrClusterAdmissionRejected
	}
	// The invitation hash is unique: the previous seed steps aside under a
	// placeholder no digest can equal before it takes kept's hash.
	const placeholder = "restore"
	steps := []struct{ from, to, key string }{
		{"", placeholder, seed.KeyFingerprint},
		{kept.InvitationHash, "", kept.KeyFingerprint},
		{placeholder, kept.InvitationHash, seed.KeyFingerprint},
	}
	for _, step := range steps {
		if step.key == "" {
			continue // No previous seed holds the slot.
		}
		result := tx.Model(&ClusterAdmission{}).Where("key_fingerprint = ? AND invitation_hash = ?", step.key, step.from).UpdateColumn("invitation_hash", step.to)
		if result.Error != nil {
			return false, result.Error
		}
		if result.RowsAffected != 1 {
			return false, ErrClusterAdmissionRejected
		}
	}
	return true, nil
}

// RestoredMaterialIndex is the material a restored member holds: MemberID is
// the member ID the restored database runs as, and Paths maps each digest it
// holds a content-addressed copy of to that copy's absolute path. The caller
// has verified those bytes.
type RestoredMaterialIndex struct {
	MemberID uint64
	Paths    map[string]string
}

// rows validates the index and returns its rows in digest order.
func (m RestoredMaterialIndex) rows(now time.Time) ([]MaterialReplica, error) {
	if m.MemberID == 0 {
		return nil, errors.New("restored material index requires a member")
	}
	digests := make([]string, 0, len(m.Paths))
	for digest, path := range m.Paths {
		if !materialDigest(digest) || path == "" || !filepath.IsAbs(path) {
			return nil, errors.New("restored material index requires a digest and an absolute file")
		}
		digests = append(digests, digest)
	}
	sort.Strings(digests)
	rows := make([]MaterialReplica, 0, len(digests))
	for _, digest := range digests {
		rows = append(rows, MaterialReplica{Digest: digest, MemberID: int64(m.MemberID), Path: m.Paths[digest], RecordedAt: now})
	}
	return rows, nil
}

// replaceRestoredMaterialIndex gives a restored database the material facts
// of the member it now runs on. The image keeps the index rows, receipts and
// manifest pointers of the members it was taken among, and the restored
// member takes the previous seed's member ID. The seed's rows would name the
// seed's data directory as this member's copies; a member that finds a row or
// receipt for its peer only probes the bytes instead of sending them, so such
// a row would never be rewritten and this member would refuse every manifest
// that lists its digest. Every receipt attests bytes on a member that is now
// revoked or on another disk, and every pointer is a publication by a member
// that is revoked or held another key, so none is kept: the restored member
// publishes again, as a new seed does.
func replaceRestoredMaterialIndex(tx *gorm.DB, rows []MaterialReplica) error {
	for _, table := range []any{&MaterialManifestRecord{}, &MaterialRemoteReceipt{}, &MaterialReplica{}} {
		if err := tx.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(table).Error; err != nil {
			return err
		}
	}
	if len(rows) == 0 {
		return nil
	}
	return tx.CreateInBatches(rows, 64).Error
}
