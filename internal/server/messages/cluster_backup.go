package messages

// Control-plane cluster backup product errors: why a member refused to write
// an archive. A refused backup leaves no archive behind.
const (
	// ErrorClusterBackupMaterialMissing: trust-root files this member requires
	// are missing, so a restore from the archive would be refused (ADR 0148).
	// {count} files are missing; {paths} lists their data-directory-relative
	// paths, comma-separated, the first 20 of them followed by "(+N)" when
	// there are more.
	ErrorClusterBackupMaterialMissing = "CLUSTER_BACKUP_MATERIAL_MISSING"
	// ErrorClusterBackupMaterialInvalid: a trust-root file is on this member
	// but cannot be archived as it stands: it is unreadable, not a regular
	// file, reached through a link, or otherwise unusable.
	ErrorClusterBackupMaterialInvalid = "CLUSTER_BACKUP_MATERIAL_INVALID"
	// ErrorClusterRestoreReplicaCopyDiscarded: the archive held {count}
	// replication copies whose bytes are not the digest they are named by, on
	// the member that took the backup; the restore left them out ({paths},
	// data-directory-relative, comma-separated, the first 20 followed by
	// "(+N)"). A copy is a cache the members send again, so the restore goes on;
	// the disk of the member that took the backup deserves a check.
	ErrorClusterRestoreReplicaCopyDiscarded = "CLUSTER_RESTORE_REPLICA_COPY_DISCARDED"
)
