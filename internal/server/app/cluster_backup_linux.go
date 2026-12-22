//go:build linux && dqlite

package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/version"
)

// ClusterBackupOptions says where a backup goes and how long it may take.
type ClusterBackupOptions struct {
	// Dir receives the archive; empty means ClusterBackupDirectory.
	Dir string
	// ConfigFile, when set, is the installation's server.yaml to archive.
	ConfigFile string
	// Timeout bounds the reads from the database processes and fetching
	// missing data-tier material and observability snapshots from peers.
	Timeout time.Duration
	// ExcludeObservability omits metrics.db, logs.db, ux.db and stats.db
	// from the archive. Default false (included, ADR 0155).
	ExcludeObservability bool
	// ObservabilityMaxBytes bounds the total bytes of observability databases
	// archived (priority: stats -> ux -> metrics -> logs). Non-positive
	// defaults to DefaultClusterBackupObservabilityMaxBytes (4 GiB).
	ObservabilityMaxBytes int64
}

// ClusterBackupDirectory is where a member keeps its backups by default.
func ClusterBackupDirectory(cfg Config) string {
	return filepath.Join(cfg.DataDir, "cluster-backups")
}

// clusterBackupLeader finds the member that answers a quorum proof naming
// itself the leader, asking this member first.
func clusterBackupLeader(ctx context.Context, addresses []string, dial func(context.Context, string) (net.Conn, error)) (cluster.QuorumProof, string, error) {
	var failures []error
	for _, address := range addresses {
		if err := ctx.Err(); err != nil {
			return cluster.QuorumProof{}, "", err
		}
		proof, err := cluster.ReadQuorumProof(ctx, address, dial)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", address, err))
			continue
		}
		for _, member := range proof.Members {
			if member.ID == proof.LeaderID && member.Address == address {
				return proof, address, nil
			}
		}
	}
	return cluster.QuorumProof{}, "", fmt.Errorf("%w: no member answered as the leader: %w", ErrClusterBackupUnavailable, errors.Join(failures...))
}

// clusterBackupTrustRootInventory runs the trust-root material inventory over
// the database image about to be archived: a member that lacks a trust-root
// file would write an archive no restore accepts (ADR 0148). Missing
// data-tier files are handled separately by clusterBackupPrepareDataMaterials
// and never refuse a backup.
//
// It answers the archive names of the inventory's trust-root files, which the
// written archive must hold.
func clusterBackupTrustRootInventory(ctx context.Context, dataDir string, st *store.Store) (required []string, resultErr error) {
	inventory, err := materials.InspectTrustRootMaterials(ctx, dataDir, st.MaterialRepo())
	var missing *materials.MissingError
	switch {
	case err == nil:
	case errors.As(err, &missing):
		return nil, clusterBackupMaterialMissing(missing, err)
	case ctx.Err() != nil:
		return nil, err
	default:
		return nil, messages.WrapProductError(messages.ErrorClusterBackupMaterialInvalid, "cluster backup refused: "+err.Error(), nil, err)
	}
	root, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return nil, err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	for _, file := range inventory.Files {
		rel, err := filepath.Rel(root, file.Path)
		if err != nil {
			return nil, err
		}
		slash := filepath.ToSlash(rel)
		if validClusterBackupName(slash) {
			required = append(required, slash)
		} else if name := "data/" + slash; validClusterBackupName(name) {
			required = append(required, name)
		}
	}
	return required, nil
}

// clusterBackupPrepareMaterials opens the database image once to verify all
// trust-root materials, prepare data-tier materials (fetching any missing
// locally from reachable peers until fetchDeadline, and listing any still
// missing), and collect online observability database snapshots (ADR 0155).
func clusterBackupPrepareMaterials(
	ctx context.Context,
	dataDir, scratch, image string,
	bundle *enrollmentBundle,
	clusterID, memberKey, memberAddress string,
	members []cluster.Member,
	opts ClusterBackupOptions,
	fetchDeadline time.Time,
) (required []string, plan clusterBackupDataPlan, obsPlan clusterBackupObsPlan, resultErr error) {
	st, err := store.OpenDatabaseImage(ctx, image)
	if err != nil {
		return nil, plan, obsPlan, err
	}
	defer func() { resultErr = errors.Join(resultErr, st.Close()) }()
	required, err = clusterBackupTrustRootInventory(ctx, dataDir, st)
	if err != nil {
		return nil, plan, obsPlan, err
	}
	plan, err = clusterBackupPrepareDataMaterials(ctx, dataDir, scratch, st, bundle, clusterID, memberKey, members, fetchDeadline)
	if err != nil {
		return nil, plan, obsPlan, err
	}
	obsPlan, err = clusterBackupPrepareObservability(ctx, dataDir, scratch, st, bundle, clusterID, memberKey, memberAddress, members, opts, fetchDeadline)
	if err != nil {
		return nil, plan, obsPlan, err
	}
	return required, plan, obsPlan, nil
}

func clusterBackupMaterialMissing(missing *materials.MissingError, cause error) error {
	paths, more := missing.Named()
	if more > 0 {
		paths = fmt.Sprintf("%s (+%d)", paths, more)
	}
	return messages.WrapProductError(messages.ErrorClusterBackupMaterialMissing, "cluster backup refused: "+cause.Error(),
		map[string]any{"count": len(missing.Files()), "paths": paths}, cause)
}

// clusterBackupHoldsRequired removes a written archive that lost a file the
// inventory required: one removed between the inventory and the copy. The
// archive writer leaves out a material file that vanished while it read; a
// restore would refuse the archive for it.
func clusterBackupHoldsRequired(dest string, written ClusterBackupManifest, required []string) error {
	held := make(map[string]bool, len(written.Files))
	for _, file := range written.Files {
		held[file.Name] = true
	}
	var gone []materials.MaterialFile
	for _, name := range required {
		if !held[name] {
			gone = append(gone, materials.MaterialFile{Path: strings.TrimPrefix(name, "data/")})
		}
	}
	if len(gone) == 0 {
		return nil
	}
	missing := materials.NewMissingError(gone)
	return errors.Join(clusterBackupMaterialMissing(missing, missing), os.Remove(dest))
}

// BackupCluster writes one archive of the cluster this installation is a
// member of, without stopping anything: the database as the leader holds it
// between two of its barriers, this member's master key and enrollment
// directory (the cluster authority and this member's key), and the files the
// database refers to by digest. It reads the database processes directly with
// this member's key, so it needs no session and works while business is
// closed. The archive holds secrets and is written as a private file.
//
// Before writing, it checks the trust-root material inventory: a member that
// lacks a trust-root file, or cannot read one, refuses with
// CLUSTER_BACKUP_MATERIAL_MISSING or CLUSTER_BACKUP_MATERIAL_INVALID and writes
// no archive. Missing data-tier files are fetched from reachable peers within
// options.Timeout; any still unavailable are left out of the archive and
// reported in Manifest.MissingMaterials with MATERIAL_NOT_ON_THIS_MEMBER
// (ADR 0148).
func resolveClusterBackupDataDir(cfg Config, options ClusterBackupOptions) (string, error) {
	fromConfig := func() (string, error) {
		file, err := serverconfig.Load(options.ConfigFile)
		if err != nil {
			return "", fmt.Errorf("cluster backup could not read %s: %w", options.ConfigFile, err)
		}
		if file.DataDir == "" {
			return "", fmt.Errorf("cluster backup requires a data directory: %s sets no data_dir", options.ConfigFile)
		}
		dir := file.DataDir
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(filepath.Dir(options.ConfigFile), dir)
		}
		return filepath.Abs(dir)
	}
	dataDir := cfg.DataDir
	if dataDir == "" {
		if options.ConfigFile != "" {
			return fromConfig()
		}
		return "", errors.New("cluster backup requires a data directory")
	}
	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return "", err
	}
	if dataDir == DefaultConfig().DataDir && options.ConfigFile != "" {
		if _, statErr := os.Stat(absDataDir); errors.Is(statErr, os.ErrNotExist) {
			return fromConfig()
		}
	}
	return absDataDir, nil
}

func BackupCluster(ctx context.Context, cfg Config, options ClusterBackupOptions) (backup ClusterBackup, resultErr error) {
	if options.Timeout <= 0 {
		return backup, errors.New("a cluster backup requires a positive timeout")
	}
	dataDir, err := resolveClusterBackupDataDir(cfg, options)
	if err != nil {
		return backup, err
	}
	cfg.DataDir = dataDir
	if cfg.DBPath == "" {
		cfg.DBPath = filepath.Join(cfg.DataDir, "gpuworks.db")
	}
	report, err := readClusterStatus(cfg)
	if err != nil {
		return backup, err
	}
	if report.clusterID == "not recorded" || report.pin == "" || len(report.cert) == 0 || len(report.key) == 0 {
		return backup, errors.New("this installation holds no cluster member identity")
	}
	ca, err := readStatusFile(filepath.Join(cfg.DataDir, enrollmentDirectory, "ca.pem"))
	if err != nil {
		return backup, err
	}
	now := time.Now().UTC()
	trust, err := identity.NewTrust(ca, report.clusterID, report.pin, now)
	if err != nil {
		return backup, err
	}
	pair, err := tls.X509KeyPair(report.cert, report.key)
	if err != nil {
		return backup, err
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return backup, err
	}
	memberKey, err := trust.VerifyMember(leaf, now)
	if err != nil {
		return backup, err
	}
	policy, _, err := ClusterTransportPolicyPath(cfg)
	if err != nil {
		return backup, err
	}
	_, config, err := trust.TLSConfigsFromPolicy(policy, report.cert, report.key, now)
	if err != nil {
		return backup, err
	}
	dial := func(ctx context.Context, target string) (net.Conn, error) {
		return (&tls.Dialer{Config: config}).DialContext(ctx, "tcp", target)
	}
	callCtx, cancel := context.WithTimeout(ctx, options.Timeout)
	defer cancel()
	addresses := []string{report.address}
	for _, member := range report.members {
		if member.address != "" && member.address != report.address {
			addresses = append(addresses, member.address)
		}
	}
	name := filepath.Base(cfg.DBPath)
	image, before, after, err := clusterBackupImage(callCtx, clusterBackupRead{
		leader: func(ctx context.Context) (cluster.QuorumProof, string, error) {
			return clusterBackupLeader(ctx, addresses, dial)
		},
		image: func(ctx context.Context, leader string) ([]byte, error) {
			return cluster.ReadDatabaseImage(ctx, leader, name, dial)
		},
		proof: func(ctx context.Context, leader string) (cluster.QuorumProof, error) {
			return cluster.ReadQuorumProof(ctx, leader, dial)
		},
	})
	if err != nil {
		return backup, err
	}
	dir := options.Dir
	if dir == "" {
		dir = ClusterBackupDirectory(cfg)
	}
	owner, err := clusterBackupTargetOwner(cfg.DataDir, dir)
	if err != nil {
		return backup, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return backup, err
	}
	if err := owner.applyToDir(dir); err != nil {
		return backup, err
	}
	scratch, err := os.MkdirTemp(dir, ".cluster-backup-image-")
	if err != nil {
		return backup, err
	}
	defer func() { resultErr = errors.Join(resultErr, os.RemoveAll(scratch)) }()
	imagePath := filepath.Join(scratch, name)
	if err := os.WriteFile(imagePath, image, 0600); err != nil {
		return backup, err
	}
	migrations, err := store.ImageMigrationVersions(callCtx, imagePath)
	if err != nil {
		return backup, err
	}
	extensions, err := store.ImageExtensionMigrationVersions(callCtx, imagePath)
	if err != nil {
		return backup, err
	}
	bundle, err := clusterBackupEnrollmentBundle(cfg.DataDir, report, trust, now)
	if err != nil {
		return backup, err
	}
	fetchDeadline, _ := callCtx.Deadline()
	required, dataPlan, obsPlan, err := clusterBackupPrepareMaterials(ctx, cfg.DataDir, scratch, imagePath, bundle, report.clusterID, memberKey, report.address, after.Members, options, fetchDeadline)
	if err != nil {
		return backup, err
	}
	manifest := ClusterBackupManifest{
		Format: ClusterBackupFormat, CreatedAt: now.Truncate(time.Second), Release: version.Version,
		ClusterID: report.clusterID, CAFingerprint: report.pin, Protocol: report.protocol, StorageTier: string(report.storageTier),
		MemberAddress: report.address, MemberKey: memberKey, EnrollmentListen: report.enrollmentListen, EnrollmentURL: report.publicURL,
		Term: before.Term, IndexFrom: before.Index, IndexTo: after.Index,
		Migrations: migrations, ExtensionMigration: extensions, Excluded: clusterBackupExcludedList(options.ExcludeObservability),
		MissingMaterials: dataPlan.missing, MissingObservability: obsPlan.missing,
	}
	for _, member := range after.Members {
		manifest.Members = append(manifest.Members, ClusterBackupMember{ID: member.ID, Address: member.Address, Role: member.Role})
	}
	entries := []clusterBackupEntry{
		{name: clusterBackupDatabaseName, path: imagePath},
		{name: "master.key", path: filepath.Join(cfg.DataDir, "master.key")},
	}
	for _, file := range []string{"ca.key", "ca.pem", "config.json", "master.binding", "server.key", "server.pem"} {
		entries = append(entries, clusterBackupEntry{name: enrollmentDirectory + "/" + file, path: filepath.Join(cfg.DataDir, enrollmentDirectory, file)})
	}
	if options.ConfigFile != "" {
		entries = append(entries, clusterBackupEntry{name: "server.yaml", path: options.ConfigFile})
	}
	material, err := clusterBackupMaterial(cfg.DataDir)
	if err != nil {
		return backup, err
	}
	entries = append(entries, mergeClusterBackupMaterialEntries(material, dataPlan)...)
	entries = append(entries, obsPlan.entries...)
	dest := filepath.Join(dir, clusterBackupArchiveName(manifest.CreatedAt))
	written, err := writeClusterBackupArchiveOwned(dest, manifest, entries, owner)
	if err != nil {
		return backup, err
	}
	if err := clusterBackupHoldsRequired(dest, written, required); err != nil {
		return backup, err
	}
	// What is returned is what a later reader will find, checked in full.
	return InspectClusterBackup(dest)
}
