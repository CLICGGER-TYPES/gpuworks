//go:build linux && dqlite

package store

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

var errNilMaterialStore = errors.New("material store is nil")

// MaterialRepo adapts *Store's material persistence operations to materialmodel
// value projections without leaking GORM entities into internal/server/materials.
type MaterialRepo struct {
	st *Store
}

var _ materialmodel.Repo = (*MaterialRepo)(nil)

// MaterialRepo returns the store-backed repository for cluster material
// replication, proof, holder and manifest operations. A nil store yields an
// untyped nil interface so callers' nil checks see no repository.
func (s *Store) MaterialRepo() materialmodel.Repo {
	if s == nil {
		return nil
	}
	return &MaterialRepo{st: s}
}

func mapMaterialStoreErr(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return materialmodel.ErrNotFound
	}
	return err
}

func clusterIdentityToModel(in ClusterIdentity) materialmodel.ClusterIdentity {
	return materialmodel.ClusterIdentity{
		ID:            in.ID,
		ClusterID:     in.ClusterID,
		CAFingerprint: in.CAFingerprint,
		Protocol:      in.Protocol,
		CreatedAt:     in.CreatedAt,
	}
}

func clusterIdentityFromModel(in materialmodel.ClusterIdentity) ClusterIdentity {
	return ClusterIdentity{
		ID:            in.ID,
		ClusterID:     in.ClusterID,
		CAFingerprint: in.CAFingerprint,
		Protocol:      in.Protocol,
		CreatedAt:     in.CreatedAt,
	}
}

func clusterAdmissionToModel(in ClusterAdmission) materialmodel.ClusterAdmission {
	return materialmodel.ClusterAdmission{
		KeyFingerprint:        in.KeyFingerprint,
		InvitationHash:        in.InvitationHash,
		Address:               in.Address,
		EnrollmentOrigin:      in.EnrollmentOrigin,
		AdmittedAt:            in.AdmittedAt,
		RevokedAt:             in.RevokedAt,
		MaterialGrantSequence: in.MaterialGrantSequence,
		MemberID:              in.MemberID,
	}
}

func manifestRecordToModel(in MaterialManifestRecord) materialmodel.MaterialManifestRecord {
	return materialmodel.MaterialManifestRecord{
		SourceMemberID: in.SourceMemberID,
		ClusterID:      in.ClusterID,
		SourceKey:      in.SourceKey,
		Digest:         in.Digest,
		Bytes:          in.Bytes,
		RecordedAt:     in.RecordedAt,
	}
}

func manifestRecordsToModel(rows []MaterialManifestRecord) []materialmodel.MaterialManifestRecord {
	if len(rows) == 0 {
		return nil
	}
	out := make([]materialmodel.MaterialManifestRecord, len(rows))
	for i, r := range rows {
		out[i] = manifestRecordToModel(r)
	}
	return out
}

func replicaToModel(in MaterialReplica) materialmodel.MaterialReplica {
	return materialmodel.MaterialReplica{
		Digest:     in.Digest,
		MemberID:   in.MemberID,
		Path:       in.Path,
		RecordedAt: in.RecordedAt,
	}
}

func replicasToModel(rows []MaterialReplica) []materialmodel.MaterialReplica {
	if len(rows) == 0 {
		return nil
	}
	out := make([]materialmodel.MaterialReplica, len(rows))
	for i, r := range rows {
		out[i] = replicaToModel(r)
	}
	return out
}

func replicasFromModel(rows []materialmodel.MaterialReplica) []MaterialReplica {
	if len(rows) == 0 {
		return nil
	}
	out := make([]MaterialReplica, len(rows))
	for i, r := range rows {
		out[i] = MaterialReplica{
			Digest:     r.Digest,
			MemberID:   r.MemberID,
			Path:       r.Path,
			RecordedAt: r.RecordedAt,
		}
	}
	return out
}

func receiptsFromModel(rows []materialmodel.MaterialRemoteReceipt) []MaterialRemoteReceipt {
	if len(rows) == 0 {
		return nil
	}
	out := make([]MaterialRemoteReceipt, len(rows))
	for i, r := range rows {
		out[i] = MaterialRemoteReceipt{
			Digest:     r.Digest,
			MemberID:   r.MemberID,
			Bytes:      r.Bytes,
			RecordedAt: r.RecordedAt,
		}
	}
	return out
}

func (r *MaterialRepo) AnyMaterialReplicasForDigests(ctx context.Context, digests []string) (bool, error) {
	if r == nil || r.st == nil {
		return false, errNilMaterialStore
	}
	return r.st.AnyMaterialReplicasForDigests(ctx, digests)
}

func (r *MaterialRepo) BatchFilesWithoutDigest(ctx context.Context, ids []string) ([]string, error) {
	if r == nil || r.st == nil {
		return nil, errNilMaterialStore
	}
	return r.st.BatchFilesWithoutDigest(ctx, ids)
}

func (r *MaterialRepo) ClusterIdentity(ctx context.Context) (materialmodel.ClusterIdentity, error) {
	if r == nil || r.st == nil {
		return materialmodel.ClusterIdentity{}, errNilMaterialStore
	}
	id, err := r.st.ClusterIdentity(ctx)
	return clusterIdentityToModel(id), err
}

func (r *MaterialRepo) ClusterMaterialReaderForVerifiedKey(ctx context.Context, clusterID, keyFingerprint string) (materialmodel.ClusterMaterialReader, error) {
	if r == nil || r.st == nil {
		return materialmodel.ClusterMaterialReader{}, errNilMaterialStore
	}
	reader, err := r.st.ClusterMaterialReaderForVerifiedKey(ctx, clusterID, keyFingerprint)
	if err != nil {
		return materialmodel.ClusterMaterialReader{}, err
	}
	return materialmodel.ClusterMaterialReader{
		Admission:    clusterAdmissionToModel(reader.Admission),
		JoinWindow:   reader.JoinWindow,
		Publications: manifestRecordsToModel(reader.Publications),
	}, nil
}

func (r *MaterialRepo) ClusterSessionRoute() (materialmodel.ClusterSessionRoute, bool) {
	if r == nil || r.st == nil {
		return materialmodel.ClusterSessionRoute{}, false
	}
	return r.st.ClusterSessionRoute()
}

func (r *MaterialRepo) ConfirmedClusterMembershipGrant(maxAge time.Duration) (materialmodel.ClusterMembershipGrant, bool) {
	if r == nil || r.st == nil {
		return materialmodel.ClusterMembershipGrant{}, false
	}
	return r.st.ConfirmedClusterMembershipGrant(maxAge)
}

func (r *MaterialRepo) CountMaterialReplicas(ctx context.Context, digest string, memberID int64) (int64, error) {
	if r == nil || r.st == nil {
		return 0, errNilMaterialStore
	}
	return r.st.CountMaterialReplicas(ctx, digest, memberID)
}

func (r *MaterialRepo) DatabaseNodeLeader() cluster.NodeLeader {
	if r == nil || r.st == nil {
		return cluster.NodeLeader{}
	}
	return r.st.DatabaseNodeLeader()
}

func (r *MaterialRepo) ForgetLocalMaterialCopies(ctx context.Context, memberID uint64, digests []string) error {
	if r == nil || r.st == nil {
		return errNilMaterialStore
	}
	return r.st.ForgetLocalMaterialCopies(ctx, memberID, digests)
}

func (r *MaterialRepo) ForgetSecretMaterialReplicas(ctx context.Context, secretDigests []string, legacyRows []materialmodel.MaterialReplica) error {
	if r == nil || r.st == nil {
		return errNilMaterialStore
	}
	return r.st.ForgetSecretMaterialReplicas(ctx, secretDigests, replicasFromModel(legacyRows))
}

func (r *MaterialRepo) GrantClusterMaterials(ctx context.Context, clusterID, keyFingerprint string) (materialmodel.ClusterAdmission, error) {
	if r == nil || r.st == nil {
		return materialmodel.ClusterAdmission{}, errNilMaterialStore
	}
	row, err := r.st.GrantClusterMaterials(ctx, clusterID, keyFingerprint)
	return clusterAdmissionToModel(row), err
}

func (r *MaterialRepo) GrantClusterMembership(ctx context.Context, expected materialmodel.ClusterIdentity, requesterKey string) (uint64, materialmodel.ClusterMembershipGrant, error) {
	if r == nil || r.st == nil {
		return 0, materialmodel.ClusterMembershipGrant{}, errNilMaterialStore
	}
	return r.st.GrantClusterMembership(ctx, clusterIdentityFromModel(expected), requesterKey)
}

func (r *MaterialRepo) GrantClusterMembershipKeys(ctx context.Context, expected materialmodel.ClusterIdentity, keys []string) (uint64, materialmodel.ClusterMembershipGrant, error) {
	if r == nil || r.st == nil {
		return 0, materialmodel.ClusterMembershipGrant{}, errNilMaterialStore
	}
	return r.st.GrantClusterMembershipKeys(ctx, clusterIdentityFromModel(expected), keys)
}

func (r *MaterialRepo) HasMaterialRemoteReceipt(ctx context.Context, digest string, memberID uint64, size int64) (bool, error) {
	if r == nil || r.st == nil {
		return false, errNilMaterialStore
	}
	return r.st.HasMaterialRemoteReceipt(ctx, digest, memberID, size)
}

func (r *MaterialRepo) LegacyNonCanonicalMaterialReplicas(ctx context.Context) ([]materialmodel.MaterialReplica, error) {
	if r == nil || r.st == nil {
		return nil, errNilMaterialStore
	}
	rows, err := r.st.LegacyNonCanonicalMaterialReplicas(ctx)
	return replicasToModel(rows), err
}

func (r *MaterialRepo) MaterialHoldersWithPrefix(ctx context.Context, prefix string) ([]materialmodel.MaterialHolder, error) {
	if r == nil || r.st == nil {
		return nil, errNilMaterialStore
	}
	return r.st.MaterialHoldersWithPrefix(ctx, prefix)
}

func (r *MaterialRepo) MaterialManifestBySource(ctx context.Context, sourceMemberID int64) (materialmodel.MaterialManifestRecord, error) {
	if r == nil || r.st == nil {
		return materialmodel.MaterialManifestRecord{}, errNilMaterialStore
	}
	row, err := r.st.MaterialManifestBySource(ctx, sourceMemberID)
	return manifestRecordToModel(row), mapMaterialStoreErr(err)
}

func (r *MaterialRepo) MaterialReplicaByDigest(ctx context.Context, digest string, memberID int64) (materialmodel.MaterialReplica, error) {
	if r == nil || r.st == nil {
		return materialmodel.MaterialReplica{}, errNilMaterialStore
	}
	row, err := r.st.MaterialReplicaByDigest(ctx, digest, memberID)
	return replicaToModel(row), mapMaterialStoreErr(err)
}

func (r *MaterialRepo) MaterialReplicasByDigests(ctx context.Context, memberID int64, digests []string) ([]materialmodel.MaterialReplica, error) {
	if r == nil || r.st == nil {
		return nil, errNilMaterialStore
	}
	rows, err := r.st.MaterialReplicasByDigests(ctx, memberID, digests)
	return replicasToModel(rows), err
}

func (r *MaterialRepo) ObservedActionLeader(ctx context.Context) (uint64, error) {
	if r == nil || r.st == nil {
		return 0, errNilMaterialStore
	}
	return r.st.ObservedActionLeader(ctx)
}

func (r *MaterialRepo) PublishMaterialManifest(ctx context.Context, expected materialmodel.ClusterIdentity, sourceMemberID uint64, sourceKey, digest string, size int64, verifiedPeers []materialmodel.ClusterTransportMember) error {
	if r == nil || r.st == nil {
		return errNilMaterialStore
	}
	return r.st.PublishMaterialManifest(ctx, clusterIdentityFromModel(expected), sourceMemberID, sourceKey, digest, size, verifiedPeers)
}

func (r *MaterialRepo) ReadMaintenancePhase(ctx context.Context) (materialmodel.MaintenancePhaseState, error) {
	if r == nil || r.st == nil {
		return materialmodel.MaintenancePhaseState{}, errNilMaterialStore
	}
	return r.st.ReadMaintenancePhase(ctx)
}

func (r *MaterialRepo) RecordLocalMaterialReplicaReference(ctx context.Context, digest string, memberID uint64, path string) error {
	if r == nil || r.st == nil {
		return errNilMaterialStore
	}
	return r.st.RecordLocalMaterialReplicaReference(ctx, digest, memberID, path)
}

func (r *MaterialRepo) RecordLocalMaterialReplicaReferences(ctx context.Context, memberID uint64, paths map[string]string) error {
	if r == nil || r.st == nil {
		return errNilMaterialStore
	}
	return r.st.RecordLocalMaterialReplicaReferences(ctx, memberID, paths)
}

func (r *MaterialRepo) RecordMaterialRemoteReceipt(ctx context.Context, digest string, memberID uint64, size int64) error {
	if r == nil || r.st == nil {
		return errNilMaterialStore
	}
	return r.st.RecordMaterialRemoteReceipt(ctx, digest, memberID, size)
}

func (r *MaterialRepo) RecordVerifiedMaterialRemoteReceipts(ctx context.Context, expected materialmodel.ClusterIdentity, localKey string, peer materialmodel.ClusterTransportMember, receipts []materialmodel.MaterialRemoteReceipt) error {
	if r == nil || r.st == nil {
		return errNilMaterialStore
	}
	return r.st.RecordVerifiedMaterialRemoteReceipts(ctx, clusterIdentityFromModel(expected), localKey, peer, receiptsFromModel(receipts))
}

func (r *MaterialRepo) RefreshTransportAuthorization(ctx context.Context) error {
	if r == nil || r.st == nil {
		return errNilMaterialStore
	}
	return r.st.RefreshTransportAuthorization(ctx)
}

func (r *MaterialRepo) StoragePolicy() materialmodel.StoragePolicy {
	if r == nil || r.st == nil {
		return materialmodel.StoragePolicy{}
	}
	return r.st.StoragePolicy()
}

func (r *MaterialRepo) TakeOverBatchFileDigest(ctx context.Context, id, digest string) (bool, error) {
	if r == nil || r.st == nil {
		return false, errNilMaterialStore
	}
	return r.st.TakeOverBatchFileDigest(ctx, id, digest)
}

func (r *MaterialRepo) TransportAuthorizationEnabled() bool {
	if r == nil || r.st == nil {
		return false
	}
	return r.st.TransportAuthorizationEnabled()
}
