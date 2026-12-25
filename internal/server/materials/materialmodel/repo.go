package materialmodel

import (
	"context"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// ReadTx is one read-only snapshot of the replicated rows that name the
// data-class files every member of a control-plane cluster holds.
type ReadTx interface {
	OfflineImageBlobRows(ctx context.Context) ([]ImageRow, error)
	BenchmarkTokenizerRows(ctx context.Context) ([]BenchmarkRunRow, error)
	BenchmarkDetailRows(ctx context.Context) ([]BenchmarkPointRow, error)
	ModelLogoRows(ctx context.Context) ([]ModelRow, error)
	CompleteCatalogPackageReferences(ctx context.Context) (CatalogPackageReferences, error)
	BatchFileDigestsAcrossTenants(ctx context.Context) ([]BatchFileDigest, error)
	BatchResultSegmentRows(ctx context.Context) ([]BatchResultSegmentRow, error)
	CatalogOriginalRows(ctx context.Context) ([]CatalogOriginalRow, error)
	AdmittedMaterialManifests(ctx context.Context, clusterID string) ([]MaterialManifestRecord, error)
	MaterialHoldersWithPrefix(ctx context.Context, prefix string) ([]MaterialHolder, error)
	MaterialTableCounts(ctx context.Context) (MaterialTableCounts, error)
	OfflineImageBlobRowsSince(ctx context.Context, wm MaterialTableWatermark) ([]MaterialImageRow, MaterialTableWatermark, error)
	CatalogPackageRowsSince(ctx context.Context, source CatalogPackageSource, wm MaterialTableWatermark) ([]MaterialCatalogPackageRow, MaterialTableWatermark, error)
	BenchmarkDetailRowsSince(ctx context.Context, wm MaterialTableWatermark) ([]MaterialBenchmarkPointRow, MaterialTableWatermark, error)
	ModelLogoRowsSince(ctx context.Context, wm MaterialTableWatermark) ([]ModelLogoRow, MaterialTableWatermark, error)
	BenchmarkTokenizerRowsSince(ctx context.Context, wm MaterialTableWatermark) ([]MaterialBenchmarkRunRow, MaterialTableWatermark, error)
	BatchFileRowsSince(ctx context.Context, wm MaterialBatchWatermark) ([]MaterialBatchFileRow, MaterialBatchWatermark, bool, error)
	BatchResultSegmentRowsSince(ctx context.Context, wm MaterialBatchWatermark) ([]MaterialBatchResultSegmentRow, MaterialBatchWatermark, bool, error)
}

// Repo is the narrow persistence contract that internal/server/materials uses
// without importing internal/server/store.
type Repo interface {
	AnyMaterialReplicasForDigests(ctx context.Context, digests []string) (bool, error)
	BatchFilesWithoutDigest(ctx context.Context, ids []string) ([]string, error)
	ClusterIdentity(ctx context.Context) (ClusterIdentity, error)
	// ClusterMaterialManifests is every published pointer of the cluster,
	// revoked sources included.
	ClusterMaterialManifests(ctx context.Context, clusterID string) ([]MaterialManifestRecord, error)
	ClusterMaterialReaderForVerifiedKey(ctx context.Context, clusterID, keyFingerprint string) (ClusterMaterialReader, error)
	ClusterSessionRoute() (ClusterSessionRoute, bool)
	ConfirmedClusterMembershipGrant(maxAge time.Duration) (ClusterMembershipGrant, bool)
	CountMaterialReplicas(ctx context.Context, digest string, memberID int64) (int64, error)
	DatabaseNodeLeader() cluster.NodeLeader
	ForgetLocalMaterialCopies(ctx context.Context, memberID uint64, digests []string) error
	ForgetSecretMaterialReplicas(ctx context.Context, secretDigests []string, legacyRows []MaterialReplica) error
	GrantClusterMaterials(ctx context.Context, clusterID, keyFingerprint string) (ClusterAdmission, error)
	GrantClusterMembership(ctx context.Context, expected ClusterIdentity, requesterKey string) (uint64, ClusterMembershipGrant, error)
	GrantClusterMembershipKeys(ctx context.Context, expected ClusterIdentity, keys []string) (uint64, ClusterMembershipGrant, error)
	HasMaterialRemoteReceipt(ctx context.Context, digest string, memberID uint64, size int64) (bool, error)
	LegacyNonCanonicalMaterialReplicas(ctx context.Context) ([]MaterialReplica, error)
	MaterialHoldersWithPrefix(ctx context.Context, prefix string) ([]MaterialHolder, error)
	MaterialManifestBySource(ctx context.Context, sourceMemberID int64) (MaterialManifestRecord, error)
	MaterialReplicaByDigest(ctx context.Context, digest string, memberID int64) (MaterialReplica, error)
	MaterialReplicasByDigests(ctx context.Context, memberID int64, digests []string) ([]MaterialReplica, error)
	ObservedActionLeader(ctx context.Context) (uint64, error)
	PublishMaterialManifest(ctx context.Context, expected ClusterIdentity, sourceMemberID uint64, sourceKey, digest string, size int64, verifiedPeers []ClusterTransportMember) error
	ReadMaintenancePhase(ctx context.Context) (MaintenancePhaseState, error)
	RecordLocalMaterialReplicaReference(ctx context.Context, digest string, memberID uint64, path string) error
	RecordLocalMaterialReplicaReferences(ctx context.Context, memberID uint64, paths map[string]string) error
	RecordMaterialRemoteReceipt(ctx context.Context, digest string, memberID uint64, size int64) error
	RecordVerifiedMaterialRemoteReceipts(ctx context.Context, expected ClusterIdentity, localKey string, peer ClusterTransportMember, receipts []MaterialRemoteReceipt) error
	RefreshTransportAuthorization(ctx context.Context) error
	StoragePolicy() StoragePolicy
	TakeOverBatchFileDigest(ctx context.Context, id, digest string) (bool, error)
	TransportAuthorizationEnabled() bool
	WithMaterialReadTx(ctx context.Context, fn func(ReadTx) error) error
	// Direct row readers (used by material_rows.go outside a MaterialReadTx).
	OfflineImageBlobRows(ctx context.Context) ([]ImageRow, error)
	BenchmarkTokenizerRows(ctx context.Context) ([]BenchmarkRunRow, error)
	BenchmarkDetailRows(ctx context.Context) ([]BenchmarkPointRow, error)
	ModelLogoRows(ctx context.Context) ([]ModelRow, error)
	CompleteCatalogPackageReferences(ctx context.Context) (CatalogPackageReferences, error)
	BatchFileDigestsAcrossTenants(ctx context.Context) ([]BatchFileDigest, error)
	BatchResultSegmentRows(ctx context.Context) ([]BatchResultSegmentRow, error)
	CatalogOriginalRows(ctx context.Context) ([]CatalogOriginalRow, error)
	AdmittedMaterialManifests(ctx context.Context, clusterID string) ([]MaterialManifestRecord, error)
	MaterialTableCounts(ctx context.Context) (MaterialTableCounts, error)
	OfflineImageBlobRowsSince(ctx context.Context, wm MaterialTableWatermark) ([]MaterialImageRow, MaterialTableWatermark, error)
	CatalogPackageRowsSince(ctx context.Context, source CatalogPackageSource, wm MaterialTableWatermark) ([]MaterialCatalogPackageRow, MaterialTableWatermark, error)
	BenchmarkDetailRowsSince(ctx context.Context, wm MaterialTableWatermark) ([]MaterialBenchmarkPointRow, MaterialTableWatermark, error)
	ModelLogoRowsSince(ctx context.Context, wm MaterialTableWatermark) ([]ModelLogoRow, MaterialTableWatermark, error)
	BenchmarkTokenizerRowsSince(ctx context.Context, wm MaterialTableWatermark) ([]MaterialBenchmarkRunRow, MaterialTableWatermark, error)
	BatchFileRowsSince(ctx context.Context, wm MaterialBatchWatermark) ([]MaterialBatchFileRow, MaterialBatchWatermark, bool, error)
	BatchResultSegmentRowsSince(ctx context.Context, wm MaterialBatchWatermark) ([]MaterialBatchResultSegmentRow, MaterialBatchWatermark, bool, error)
}
