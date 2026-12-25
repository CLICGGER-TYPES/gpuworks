package store

import "gorm.io/gorm"

// addClusterAdmissionMemberIDAndReplacement adds ClusterAdmission.MemberID
// (with a unique partial index on member_id <> 0) and
// ClusterInvitation.ReplacesKeyFingerprint (with a partial index on
// replaces_key_fingerprint <> ”) per ADR 0137 decisions 19 and 22.
func addClusterAdmissionMemberIDAndReplacement(db *gorm.DB) error {
	if db.Migrator().HasTable("cluster_admissions") {
		if !db.Migrator().HasColumn("cluster_admissions", "member_id") {
			if err := db.Exec(`ALTER TABLE cluster_admissions ADD COLUMN member_id integer NOT NULL DEFAULT 0`).Error; err != nil {
				return err
			}
		}
		if err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_cluster_admission_member_id ON cluster_admissions (member_id) WHERE member_id <> 0`).Error; err != nil {
			return err
		}
	}
	if db.Migrator().HasTable("cluster_invitations") {
		if !db.Migrator().HasColumn("cluster_invitations", "replaces_key_fingerprint") {
			if err := db.Exec(`ALTER TABLE cluster_invitations ADD COLUMN replaces_key_fingerprint varchar(64) NOT NULL DEFAULT ''`).Error; err != nil {
				return err
			}
		}
		if err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_cluster_invitation_replaces ON cluster_invitations (replaces_key_fingerprint) WHERE replaces_key_fingerprint <> ''`).Error; err != nil {
			return err
		}
	}
	return nil
}
