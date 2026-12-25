package store

import (
	"context"
	"database/sql"
	"time"
)

// ClusterMaterialReader is an admitted key's standing to read a member's
// bytes on the holder routes (ADR 0148 decision 1): its admission, and how
// long after the admission it may read before it is a database member.
type ClusterMaterialReader struct {
	Admission ClusterAdmission
	// JoinWindow is how long the invitation the key claimed was valid
	// (ExpiresAt − CreatedAt), at most MaxClusterInvitationTTL. It is zero
	// for the seed, which claimed none.
	JoinWindow time.Duration
	// Publications are the current manifest pointers of the sources whose
	// admission is not revoked, as AdmittedMaterialManifests reads them, in
	// no particular order: one per source. They come from the same
	// statement as the admission, so the holder routes classify against the
	// publications of the moment of the request (ADR 0148 decision 1).
	Publications []MaterialManifestRecord
}

// ClusterMaterialReaderForVerifiedKey reads the admission of a key whose
// possession the caller has verified, the invitation it claimed and the
// current publications of the sources that are not revoked, in one
// statement outside the writer queue, as ClusterAdmissionForVerifiedKey
// does. The statement answers one row per publication (one row when there
// is none), so its rows are bounded by the number of sources. It grants nothing and writes nothing: a revoked or unknown key is
// refused (ClusterAdmissionRefusal), and so is an admission whose
// invitation is missing. Like the material grant it replaces on those
// routes, it answers ErrMaintenanceNotServing while the cluster is not
// serving, so nothing is read during a freeze.
func (s *Store) ClusterMaterialReaderForVerifiedKey(ctx context.Context, clusterID, keyFingerprint string) (ClusterMaterialReader, error) {
	if !validClusterDigest(keyFingerprint, 32) {
		return ClusterMaterialReader{}, ErrClusterAdmissionRejected
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	type snapshotRow struct {
		Phase     MaintenancePhaseState `gorm:"embedded;embeddedPrefix:phase_"`
		Identity  ClusterIdentity       `gorm:"embedded;embeddedPrefix:identity_"`
		Admission ClusterAdmission      `gorm:"embedded;embeddedPrefix:admission_"`
		// The invitation's two times; NULL for the seed and for a missing
		// invitation.
		InvitationCreatedAt sql.NullTime
		InvitationExpiresAt sql.NullTime
		// One publication; NULL when there is none.
		PublicationSourceMemberID sql.NullInt64
		PublicationSourceKey      sql.NullString
		PublicationDigest         sql.NullString
		PublicationBytes          sql.NullInt64
	}
	var rows []snapshotRow
	db := s.db.WithContext(ctx)
	err := db.Raw(clusterMaterialReaderQuery, keyFingerprint).Scan(&rows).Error
	if err != nil {
		if identityErr := requireClusterIdentity(db, clusterID); identityErr != nil {
			return ClusterMaterialReader{}, identityErr
		}
		return ClusterMaterialReader{}, err
	}
	if len(rows) == 0 {
		return ClusterMaterialReader{}, ErrMaintenancePhaseUnavailable
	}
	snapshot := rows[0]
	if !validMaintenancePhase(snapshot.Phase.Phase) || snapshot.Phase.Revision <= 0 {
		return ClusterMaterialReader{}, ErrMaintenancePhaseUnavailable
	}
	if err := requireServingClusterPhase(snapshot.Phase); err != nil {
		return ClusterMaterialReader{}, err
	}
	if snapshot.Identity.ID == 0 {
		return ClusterMaterialReader{}, ErrClusterNotInitialized
	}
	if snapshot.Identity.ClusterID != clusterID || snapshot.Identity.Protocol != ClusterProtocolVersion {
		return ClusterMaterialReader{}, ErrClusterIdentityConflict
	}
	if snapshot.Admission.KeyFingerprint == "" {
		return ClusterMaterialReader{}, &ClusterAdmissionRefusal{Key: keyFingerprint}
	}
	reader := ClusterMaterialReader{Admission: snapshot.Admission}
	for _, row := range rows {
		if row.PublicationDigest.Valid {
			reader.Publications = append(reader.Publications, MaterialManifestRecord{
				SourceMemberID: row.PublicationSourceMemberID.Int64, ClusterID: clusterID, SourceKey: row.PublicationSourceKey.String,
				Digest: row.PublicationDigest.String, Bytes: row.PublicationBytes.Int64,
			})
		}
	}
	if snapshot.Admission.InvitationHash == "" {
		return reader, nil
	}
	if !snapshot.InvitationCreatedAt.Valid || !snapshot.InvitationExpiresAt.Valid {
		// An admission names an invitation that is gone: fail closed.
		return ClusterMaterialReader{}, &ClusterAdmissionRefusal{Key: keyFingerprint}
	}
	reader.JoinWindow = min(max(snapshot.InvitationExpiresAt.Time.Sub(snapshot.InvitationCreatedAt.Time), 0), MaxClusterInvitationTTL)
	return reader, nil
}

// clusterMaterialReaderQuery is ClusterMaterialReaderForVerifiedKey's one
// statement. The admission is found by its primary key and each source's
// by its own; material_manifest_records has one row per source.
const clusterMaterialReaderQuery = `SELECT p.phase AS phase_phase, p.revision AS phase_revision,
		i.id AS identity_id, i.cluster_id AS identity_cluster_id,
		i.ca_fingerprint AS identity_ca_fingerprint, i.protocol AS identity_protocol,
		i.created_at AS identity_created_at,
		a.key_fingerprint AS admission_key_fingerprint, a.invitation_hash AS admission_invitation_hash,
		a.address AS admission_address, a.enrollment_origin AS admission_enrollment_origin,
		a.admitted_at AS admission_admitted_at, a.revoked_at AS admission_revoked_at,
		a.material_grant_sequence AS admission_material_grant_sequence,
		a.member_id AS admission_member_id,
		v.created_at AS invitation_created_at, v.expires_at AS invitation_expires_at,
		m.source_member_id AS publication_source_member_id, m.source_key AS publication_source_key,
		m.digest AS publication_digest, m.bytes AS publication_bytes
		FROM (SELECT 1) AS singleton
		LEFT JOIN maintenance_phase AS p ON p.id = 1
		LEFT JOIN cluster_identities AS i ON i.id = 1
		LEFT JOIN cluster_admissions AS a ON a.key_fingerprint = ? AND a.revoked_at IS NULL
		LEFT JOIN cluster_invitations AS v ON v.token_hash = a.invitation_hash AND a.invitation_hash <> '' AND v.cluster_id = i.cluster_id
		LEFT JOIN material_manifest_records AS m ON a.key_fingerprint IS NOT NULL AND m.cluster_id = i.cluster_id
			AND EXISTS (SELECT 1 FROM cluster_admissions AS s WHERE s.key_fingerprint = m.source_key AND s.revoked_at IS NULL)`
