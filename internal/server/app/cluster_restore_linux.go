//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ErrClusterRestoreRefused reports a restore that did not start: the target
// is not empty, a member of the cluster still answers, or the archive is not
// one this installation can be rebuilt from. Nothing was changed.
var ErrClusterRestoreRefused = errors.New("cluster restore refused")

// ClusterRestoreOptions bounds a restore and names where the archived
// server.yaml goes when the installation has none.
type ClusterRestoreOptions struct {
	ConfigFile string
	Timeout    time.Duration
}

// ClusterRestoreResult says what a restore built. Rejoin lists the database
// addresses of the archive's other members: their admissions are revoked, and
// each joins the restored cluster again from an empty data directory.
type ClusterRestoreResult struct {
	Manifest ClusterBackupManifest
	Member   cluster.Member
	Rejoin   []string
	// Generation is the cluster generation the restore wrote into the
	// database and the restored member's identity; 0 when the image's
	// schema predates generations and none was written
	// (docs/adr/0137-membership-and-cluster-generation.md).
	Generation uint64
	// Notices are what the restore found and went on past, each a code with
	// its parameters: CLUSTER_RESTORE_REPLICA_COPY_DISCARDED.
	Notices []*messages.ProductError
}

// clusterRestoreAnswering returns the first address a process still listens
// on. A refused or unanswered connection is the expected state of a stopped
// cluster; only an accepted connection counts.
func clusterRestoreAnswering(ctx context.Context, addresses []string) string {
	seen := make(map[string]bool)
	for _, address := range addresses {
		if address == "" || seen[address] {
			continue
		}
		seen[address] = true
		conn, err := (&net.Dialer{Timeout: 1500 * time.Millisecond}).DialContext(ctx, "tcp", address)
		if err == nil {
			_ = conn.Close()
			return address
		}
	}
	return ""
}

// RestoreClusterMember rebuilds this installation's data directory from a
// cluster backup as the only member of the restored cluster. It is run with
// every member stopped, on the host that holds the addresses of the member
// that took the backup, into a data directory that does not exist or is
// empty, at the path the member's data directory had: the database names
// some files by their full path. The database keeps the image's schema: no
// migration runs. The other members' admissions are revoked; they join again
// like new members.
//
// The restore writes a new, higher cluster generation into the database and
// into the restored member's identity: a member started later from a data
// directory of before the restore hears it from any restored member and
// refuses business (docs/adr/0137-membership-and-cluster-generation.md).
//
// Every trust-root file the restored member requires must be in the archive,
// at its path and with its bytes; an archive that lacks one is refused.
// Data-tier files absent from the archive do not refuse a restore and are
// fetched by background completion once a holder is online (ADR 0148).
//
// The data directory appears complete or not at all. A failure leaves the
// target as it was and removes the private staging directory.
func RestoreClusterMember(ctx context.Context, cfg Config, archive string, options ClusterRestoreOptions) (result ClusterRestoreResult, resultErr error) {
	if options.Timeout <= 0 {
		return result, errors.New("a cluster restore requires a positive timeout")
	}
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrClusterRestoreRefused, fmt.Sprintf(format, args...))
	}
	dataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil || cfg.DataDir == "" {
		return result, refuse("a data directory is required")
	}
	name := filepath.Base(clusterBackupDatabaseName)
	if cfg.DBPath != "" && filepath.Clean(cfg.DBPath) != filepath.Join(dataDir, name) {
		return result, refuse("the database path must be %s inside the data directory", name)
	}
	if entries, err := os.ReadDir(dataDir); err == nil && len(entries) != 0 {
		return result, refuse("%s is not empty; move the old data directory aside first", dataDir)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return result, err
	}
	backup, err := InspectClusterBackup(archive)
	if err != nil {
		return result, err
	}
	manifest := backup.Manifest
	result.Manifest = manifest
	ctx, cancel := context.WithTimeout(ctx, options.Timeout)
	defer cancel()
	addresses := []string{manifest.MemberAddress, manifest.EnrollmentListen}
	for _, member := range manifest.Members {
		addresses = append(addresses, member.Address)
	}
	if address := clusterRestoreAnswering(ctx, addresses); address != "" {
		return result, refuse("a process answers at %s; stop every member of the cluster before restoring", address)
	}
	stage, err := os.MkdirTemp(filepath.Dir(dataDir), ".cluster-restore-")
	if err != nil {
		return result, err
	}
	// The stage holds the cluster authority's key and the master key.
	defer func() { resultErr = errors.Join(resultErr, os.RemoveAll(stage)) }()
	unpacked := filepath.Join(stage, "unpacked")
	data := filepath.Join(stage, "data")
	converted := filepath.Join(stage, "converted")
	for _, dir := range []string{unpacked, data, converted, filepath.Join(stage, "single"), filepath.Join(stage, "verification")} {
		if err := os.Mkdir(dir, 0700); err != nil {
			return result, err
		}
	}
	if _, err := readClusterBackup(archive, unpacked); err != nil {
		return result, err
	}
	for _, own := range append(slices.Clone(clusterBackupOwnFiles), clusterBackupOwnDirectories...) {
		if err := os.Rename(filepath.Join(unpacked, own), filepath.Join(data, own)); err != nil {
			return result, err
		}
	}
	for _, material := range append(slices.Clone(clusterBackupMaterialDirectories), clusterBackupMaterialFiles...) {
		err := os.Rename(filepath.Join(unpacked, "data", material), filepath.Join(data, material))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return result, err
		}
	}
	// The member's inventory resolves the database's full paths against the
	// data directory it serves from, which is the target, not the stage.
	parent, err := filepath.EvalSymlinks(filepath.Dir(dataDir))
	if err != nil {
		return result, err
	}
	served := filepath.Join(parent, filepath.Base(dataDir))
	bundle, err := readEnrollmentBundle(data, false)
	if err != nil {
		return result, err
	}
	if bundle == nil || bundle.info.ClusterID != manifest.ClusterID || bundle.info.CAFingerprint != manifest.CAFingerprint {
		return result, fmt.Errorf("%w: the enrollment directory is not the manifest's cluster", ErrClusterBackupInvalid)
	}
	now := time.Now().UTC()
	memberKey, err := bundle.trust.VerifyMember(bundle.leaf(), now)
	if err != nil {
		return result, err
	}
	host, _, err := net.SplitHostPort(manifest.MemberAddress)
	if err != nil || memberKey != manifest.MemberKey || bundle.leaf().VerifyHostname(host) != nil {
		return result, fmt.Errorf("%w: the member key is not the one the manifest names for %s", ErrClusterBackupInvalid, manifest.MemberAddress)
	}
	tier, err := storagetier.Parse(bundle.info.StorageTier)
	if err != nil {
		return result, err
	}
	cluster.UseStorageTier(tier)
	expected := store.ClusterIdentity{ClusterID: manifest.ClusterID, CAFingerprint: manifest.CAFingerprint, Protocol: manifest.Protocol}

	// A private single member receives the image; the same conversion an
	// installation uses then gives it this member's address and key.
	single := filepath.Join(stage, "single", name)
	replicas, corrupt := restoredMaterialReplicas(manifest.Files, served)
	// A copy whose bytes are not its name's would answer a rejoining member's
	// probe wrongly and refuse the upload that replaces it: leave it out, and
	// say so.
	for _, name := range corrupt {
		if err := os.Remove(filepath.Join(data, filepath.FromSlash(strings.TrimPrefix(name, "data/")))); err != nil {
			return result, err
		}
	}
	floor := restoredGenerationFloor(bundle.info.Generation, now)
	rejoin, revoked, generation, err := restoreClusterImage(ctx, single+".dqlite", name, filepath.Join(unpacked, filepath.FromSlash(clusterBackupDatabaseName)), expected, memberKey, data, served, replicas, floor)
	if err != nil {
		return result, err
	}
	result.Rejoin = rejoin
	if generation != 0 {
		if err := recordEnrollmentGeneration(data, generation); err != nil {
			return result, err
		}
	}
	result.Generation = generation
	cert, err := os.ReadFile(filepath.Join(data, enrollmentDirectory, "server.pem"))
	if err != nil {
		return result, err
	}
	key, err := os.ReadFile(filepath.Join(data, enrollmentDirectory, "server.key"))
	if err != nil {
		return result, err
	}
	// The first policy names the revoked keys: a running member refuses a
	// refresh that adds a revocation, so one written without them would stop
	// following the database, and no member could join.
	policy := identity.TransportPolicy{ClusterID: manifest.ClusterID, CAFingerprint: manifest.CAFingerprint, Revision: 1, AllowedKeys: []string{memberKey}, RevokedKeys: revoked}
	authorize, err := policy.Authorizer(manifest.ClusterID, manifest.CAFingerprint)
	if err != nil {
		return result, err
	}
	listen, dial, err := bundle.trust.TLSConfigs(cert, key, now, authorize)
	if err != nil {
		return result, err
	}
	target := cluster.DatabaseConfig{
		Dir: filepath.Join(converted, name+".dqlite"), Address: manifest.MemberAddress, Name: name,
		ListenTLS: listen, DialTLS: dial, TLSCertPEM: cert, TLSKeyPEM: key, TLSCACertPEM: bundle.ca,
		TransportPolicyPath: filepath.Join(stage, "verification", "policy.json"),
	}
	if err := identity.PublishTransportPolicy(target.TransportPolicyPath, 0, policy); err != nil {
		return result, err
	}
	member, err := cluster.PrepareSingleMemberAddress(ctx, single, filepath.Join(stage, "conversion"), target)
	if err != nil {
		return result, err
	}
	result.Member = member
	if err := cluster.PrepareDatabaseTransport(target.Dir, manifest.MemberAddress, manifest.ClusterID, manifest.CAFingerprint, bundle.ca, cert, key, policy); err != nil {
		return result, err
	}
	db, err := cluster.OpenConfiguredDatabase(ctx, target.Dir, name)
	if err != nil {
		return result, err
	}
	verifyErr := restoredClusterIdentity(ctx, db, expected)
	if err := errors.Join(verifyErr, db.Close()); err != nil {
		return result, err
	}
	// Only the database directory moves into the data directory; what the
	// conversion and the verification start left beside it stays in the stage.
	if err := os.Rename(target.Dir, filepath.Join(data, name+".dqlite")); err != nil {
		return result, err
	}
	if err := restoreClusterObservability(ctx, manifest, unpacked, data, generation); err != nil {
		return result, err
	}
	if err := syncAddressActivationTree(ctx, data); err != nil {
		return result, err
	}
	if options.ConfigFile != "" {
		archived := filepath.Join(unpacked, "server.yaml")
		if _, err := os.Lstat(options.ConfigFile); errors.Is(err, os.ErrNotExist) {
			if raw, err := os.ReadFile(archived); err == nil {
				if err := os.WriteFile(options.ConfigFile, raw, 0600); err != nil {
					return result, err
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return result, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	// An empty target directory is removed so the complete one can take its
	// name; the rename never replaces anything.
	if err := os.Remove(dataDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return result, err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, data, unix.AT_FDCWD, dataDir, unix.RENAME_NOREPLACE); err != nil {
		return result, fmt.Errorf("publish the restored data directory: %w", err)
	}
	if err := syncEnrollmentDirectory(filepath.Dir(dataDir)); err != nil {
		return result, err
	}
	// Only a restore that completed says what it went on past.
	if notice := discardedReplicaCopies(corrupt); notice != nil {
		result.Notices = append(result.Notices, notice)
	}
	return result, nil
}

// restoreClusterImage loads the image into a new private single-member
// database, checks that data holds every trust-root file the restored member
// serving from served requires, indexes replicas as the restored member's
// copies in place of the image's material index, revokes every admission but
// the restoring member's, and writes the restored cluster's generation, at
// least floor.
func restoreClusterImage(ctx context.Context, dir, name, image string, expected store.ClusterIdentity, memberKey, data, served string, replicas map[string]string, floor uint64) (rejoin, revoked []string, generation uint64, resultErr error) {
	db, err := cluster.OpenSingleDatabase(ctx, dir, name)
	if err != nil {
		return nil, nil, 0, err
	}
	defer func() { resultErr = errors.Join(resultErr, db.Close()) }()
	st, err := store.OpenReplicated(ctx, db.SQL, db.Scheduling, bus.New(), store.ReplicatedBackend())
	if err != nil {
		return nil, nil, 0, err
	}
	defer func() { resultErr = errors.Join(resultErr, st.Close()) }()
	if err := st.RestoreDatabaseImage(ctx, image); err != nil {
		return nil, nil, 0, err
	}
	actual, err := st.ClusterIdentity(ctx)
	if err != nil {
		return nil, nil, 0, err
	}
	if actual.ClusterID != expected.ClusterID || actual.CAFingerprint != expected.CAFingerprint || actual.Protocol != expected.Protocol {
		return nil, nil, 0, fmt.Errorf("%w: the database image belongs to another cluster", ErrClusterBackupInvalid)
	}
	// The trust-root inventory a member's material replication takes: missing
	// trust-root files would close the member once it starts, whereas data-tier
	// files absent from the archive are fetched by completion once a holder is
	// online (ADR 0148).
	if _, err := materials.InspectMaterials(ctx, data, served, st.MaterialRepo(), true); err != nil {
		return nil, nil, 0, fmt.Errorf("%w: the archive does not give the restored member at %s every trust-root file it requires: %w", ErrClusterRestoreRefused, served, err)
	}
	return st.TakeRestoredImage(ctx, expected.ClusterID, memberKey, store.RestoredMaterialIndex{MemberID: db.ID, Paths: replicas}, floor)
}

// restoredGenerationFloor is the least generation a restore writes: above
// the generation the backed-up member's identity records, and no lower than
// the restoring host's clock in milliseconds, so that restoring the same
// archive twice, or an older archive after a newer one, still goes higher
// (docs/adr/0137-membership-and-cluster-generation.md decision 11). The
// database's own generation plus one is the third bound; the store applies
// it.
func restoredGenerationFloor(identity uint64, now time.Time) uint64 {
	floor := identity + 1
	if millis := now.UnixMilli(); millis > 0 {
		floor = max(floor, uint64(millis))
	}
	return floor
}

// restoredMaterialReplicas names the content-addressed copies an archive
// gives the restored member, at the canonical paths it serves them from. The
// image's own index names the copies of the member whose ID the restored
// member takes, which is the previous seed and not necessarily the member
// that took the backup. Unpacking checked every entry against the manifest's
// digest, so an entry named by its own digest is a copy of those bytes;
// corrupt lists the archive names of entries placed as a copy whose bytes
// have another digest. Anything else under the directory is neither.
func restoredMaterialReplicas(files []ClusterBackupFile, served string) (paths map[string]string, corrupt []string) {
	paths = make(map[string]string)
	for _, file := range files {
		rest, ok := strings.CutPrefix(file.Name, "data/material-replicas/")
		if !ok {
			continue
		}
		prefix, digest, ok := strings.Cut(rest, "/")
		if !ok || !materials.ValidDigest(digest) || prefix != digest[:2] {
			continue
		}
		if file.SHA256 != digest || file.Size <= 0 {
			corrupt = append(corrupt, file.Name)
			continue
		}
		paths[digest] = filepath.Join(served, "material-replicas", prefix, digest)
	}
	return paths, corrupt
}

// discardedReplicaCopies is the notice of the replication copies a restore
// left out, nil when there are none.
func discardedReplicaCopies(names []string) *messages.ProductError {
	if len(names) == 0 {
		return nil
	}
	files := make([]materials.MaterialFile, 0, len(names))
	for _, name := range names {
		files = append(files, materials.MaterialFile{Path: strings.TrimPrefix(name, "data/")})
	}
	missing := materials.NewMissingError(files)
	paths, more := missing.Named()
	if more > 0 {
		paths = fmt.Sprintf("%s (+%d)", paths, more)
	}
	return messages.NewProductError(messages.ErrorClusterRestoreReplicaCopyDiscarded,
		fmt.Sprintf("the archive held %d replication copies whose bytes differ from their names; the restore left them out: %s", len(names), paths),
		map[string]any{"count": len(names), "paths": paths})
}

// restoredClusterIdentity reads the cluster identity through the restored
// member's own address and key. It does not compare schemas: the image keeps
// the schema of the release that wrote it.
func restoredClusterIdentity(ctx context.Context, db *cluster.Database, expected store.ClusterIdentity) (resultErr error) {
	if id, pin := db.TransportIdentity(); id != expected.ClusterID || pin != expected.CAFingerprint {
		return store.ErrClusterIdentityConflict
	}
	st, err := store.OpenReplicated(ctx, db.SQL, db.Scheduling, bus.New(), store.ReplicatedBackend())
	if err != nil {
		return err
	}
	actual, err := st.ClusterIdentity(ctx)
	if err != nil {
		return err
	}
	if actual.ClusterID != expected.ClusterID || actual.CAFingerprint != expected.CAFingerprint || actual.Protocol != expected.Protocol {
		return store.ErrClusterIdentityConflict
	}
	return nil
}

// recordEnrollmentGeneration makes generation the cluster generation the
// installation in dataDir records (docs/adr/0137-membership-and-cluster-generation.md).
// A record never goes down: a lower generation leaves the file as it is.
func recordEnrollmentGeneration(dataDir string, generation uint64) error {
	return rewriteEnrollmentInfo(dataDir, "record cluster generation", func(settings *EnrollmentInfo) (bool, error) {
		if generation <= settings.Generation {
			return false, nil
		}
		settings.Generation = generation
		return true, nil
	})
}
