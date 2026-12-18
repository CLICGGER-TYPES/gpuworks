package store

import "time"

// ClusterIdentity is explicitly initialized once, never synthesized by reads.
// The CA fingerprint binds invitations to the authenticated cluster transport.
//
// Ownership: platform.
type ClusterIdentity struct {
	ID            uint   `gorm:"primaryKey;autoIncrement:false;check:cluster_identity_singleton,id = 1"`
	ClusterID     string `gorm:"size:32;not null;uniqueIndex"`
	CAFingerprint string `gorm:"size:64;not null"`
	Protocol      uint   `gorm:"not null"`
	CreatedAt     time.Time
	// The table also has generation (migration 311), the cluster generation
	// this data belongs to: 0 until a restore, then the higher one each
	// restore writes (docs/adr/0137-membership-and-cluster-generation.md).
	// It is not a field: this program opens databases of earlier schemas (a
	// restored image, a cluster before its upgrade window), and a mapped
	// column would fail every read of the identity on them. Store reads it
	// with ClusterGeneration and only a restore writes it.
}

// ClusterInvitation contains no bearer secret. Consumption and the associated
// admission are committed together; old records remain to reject replay.
//
// Ownership: platform.
type ClusterInvitation struct {
	TokenHash string `gorm:"primaryKey;size:64"`
	ClusterID string `gorm:"size:32;not null;index"`
	IssuedBy  uint   `gorm:"not null"`
	// An administrator may authorize a second certificate hostname for the
	// invited member. This is not the member-published endpoint directory.
	AuthorizedEnrollmentOrigin string `gorm:"size:512;not null;default:''"`
	// ReplacesKeyFingerprint binds this invitation to replace one existing
	// member in a single-step replacement (ADR 0137 decision 22). Empty for
	// ordinary joins.
	ReplacesKeyFingerprint string `gorm:"size:64;not null;default:'';index:idx_cluster_invitation_replaces,where:replaces_key_fingerprint <> ''"`
	CreatedAt              time.Time
	ExpiresAt              time.Time `gorm:"not null"`
	ConsumedAt             *time.Time
}

// ClusterAdmission records permission, not the live Raft role or readiness.
// A caller must verify possession of the bound public key before resuming.
// Revocation is retained; writing this row alone does not revoke transport TLS.
//
// Ownership: platform.
type ClusterAdmission struct {
	KeyFingerprint string `gorm:"primaryKey;size:64"`
	// Empty only for the unique seed: the member admitted by the explicit
	// offline seed operation, or the member a cluster backup was restored onto
	// (RevokeOtherClusterAdmissions).
	InvitationHash string `gorm:"size:64;not null;uniqueIndex"`
	Address        string `gorm:"size:255;not null;uniqueIndex:idx_cluster_admission_address,where:revoked_at IS NULL"`
	// Empty until the member proves its key and publishes a public HTTPS
	// endpoint. This is independent of the database transport address.
	EnrollmentOrigin string `gorm:"size:512;not null;default:''"`
	AdmittedAt       time.Time
	RevokedAt        *time.Time
	// MaterialGrantSequence forces each private-material authorization to
	// commit a distinct replicated write. It is not delivery or readiness.
	MaterialGrantSequence int64 `gorm:"not null;default:0;check:cluster_material_grant_sequence,material_grant_sequence >= 0"`
	// MemberID is the Raft member ID of the node admitted by this row, stored
	// as signed int64 (same 64 bits as uint64); 0 until written before
	// StartClusterRaft or backfilled by the member (ADR 0137 decision 19).
	MemberID int64 `gorm:"not null;default:0;uniqueIndex:idx_cluster_admission_member_id,where:member_id <> 0"`
}

// ActionGrantRosterRecord retains each replicated roster revision. A database
// row is not an agent trust anchor; agents must pin and authenticate the roster
// independently before using its members to verify action grants.
//
// Ownership: platform.
type ActionGrantRosterRecord struct {
	ClusterID      string `gorm:"primaryKey;size:32;not null"`
	Revision       int64  `gorm:"primaryKey;not null;check:action_grant_roster_revision,revision > 0"`
	NotAfterUnixMS int64  `gorm:"not null;check:action_grant_roster_expiry,not_after_unix_ms > 0"`
	CreatedAt      time.Time
}

// ActionGrantRosterMemberRecord stores the exact Ed25519 verification key for
// a member in one roster revision. A transport certificate fingerprint alone
// cannot reconstruct these bytes.
//
// Ownership: platform.
type ActionGrantRosterMemberRecord struct {
	ClusterID string `gorm:"primaryKey;size:32;not null"`
	Revision  int64  `gorm:"primaryKey;not null"`
	// Raft IDs span uint64. SQLite stores the same 64 bits as a signed INTEGER;
	// casting back to uint64 restores IDs with the high bit set.
	MemberID  int64  `gorm:"primaryKey;not null;check:action_grant_roster_member_id,member_id <> 0"`
	Role      string `gorm:"size:16;not null"`
	KeyID     string `gorm:"size:128;not null"`
	PublicKey []byte `gorm:"not null"`
	Revoked   bool   `gorm:"not null"`
}

// ActionGrantReservation records one majority-committed issuer decision.
// The maximum old-authority expiry is derived by MAX(not_after_unix_ms) for a
// scheduling generation; no separately mutable lease counter is needed.
//
// Ownership: platform.
type ActionGrantReservation struct {
	GrantID              string `gorm:"primaryKey;size:128"`
	ClusterID            string `gorm:"size:32;not null"`
	SchedulingGeneration uint64 `gorm:"not null;index:idx_action_grant_generation_expiry"`
	NodeUUID             string `gorm:"size:64;not null;default:'';index;index:idx_action_grant_conflict,priority:1"`
	ActionFamily         string `gorm:"size:64;not null;default:''"`
	ConflictResourceID   string `gorm:"size:512;not null;default:'';index:idx_action_grant_conflict,priority:2"`
	OwnerMemberID        uint64 `gorm:"not null;default:0;serializer:raft_member_id"`
	SessionGeneration    uint64 `gorm:"not null;default:0;serializer:raft_member_id"`
	SessionUUID          string `gorm:"size:128;not null;default:''"`
	ConnectionID         string `gorm:"size:128;not null;default:''"`
	RosterRevision       uint64 `gorm:"not null"`
	NotAfterUnixMS       int64  `gorm:"not null;index:idx_action_grant_generation_expiry"`
	ClaimsSHA256         string `gorm:"size:64;not null"`
	CreatedAt            time.Time
}

// ActionDrainBarrier records that all reservations from prior generations
// expired and their bound agent sessions reported no unfinished calls. One
// row per cluster makes the hot reservation path a single replicated lookup.
//
// Ownership: platform.
type ActionDrainBarrier struct {
	ClusterID         string `gorm:"primaryKey;size:32"`
	ThroughGeneration uint64 `gorm:"not null"`
	ConfirmedAt       time.Time
}

// ActionRosterDrainBarrier records the old roster revisions whose grants
// expired and whose bound agent ledgers reported no unfinished calls.
//
// Ownership: platform.
type ActionRosterDrainBarrier struct {
	ClusterID       string `gorm:"primaryKey;size:32"`
	ThroughRevision uint64 `gorm:"not null"`
	ConfirmedAt     time.Time
}
