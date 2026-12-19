package store

import "time"

// Provider is a configured cloud account (credentials AES-GCM encrypted).
//
// Ownership: platform.
type Provider struct {
	ID          uint   `gorm:"primaryKey"`
	Name        string `gorm:"size:64"`       // user label
	Kind        string `gorm:"size:32;index"` // runpod | compshare | autodl | vast
	CredsCipher string `gorm:"type:text"`     // ciphertext (AES-GCM, base64) of JSON provider.Credentials
	State       string `gorm:"size:16"`       // valid | invalid
	// SyncedAt is when the vendor last listed the account's instances
	// successfully (a sync); nil until the first one. A failed listing leaves
	// it as it was.
	SyncedAt  *time.Time
	CreatedAt time.Time
	UpdatedAt time.Time
}

// ProviderInstance is a vendor instance discovered under a provider account.
//
// Ownership: platform.
type ProviderInstance struct {
	ID             uint   `gorm:"primaryKey"`
	ProviderID     uint   `gorm:"index:idx_pi,unique,priority:1"`
	ExternalID     string `gorm:"size:128;index:idx_pi,unique,priority:2"`
	Name           string `gorm:"size:128"`
	GPUModel       string `gorm:"size:128"`
	GPUCount       int
	Power          string `gorm:"size:16"`
	PricePerHr     float64
	Region         string `gorm:"size:64"`
	PublicIP       string `gorm:"size:64"`
	SSHPort        int
	SSHUser        string `gorm:"size:32"`
	SSHConnections string `gorm:"type:text"` // JSON []provider.SSHConnection
	Kind           string `gorm:"size:16"`   // container | vm
	// ManagedCluster is the vendor's managed Kubernetes cluster the instance
	// is a node of (provider.Instance.Cluster); such an instance joins
	// through its cluster's DaemonSet, never by an agent installed on it.
	ManagedCluster string `gorm:"size:128"`
	// HPCClusterID is the vendor's HPC cluster (provider.Instance.HPC) the
	// instance is a compute node of, with the cluster's name and scheduler
	// as the vendor reported them at the last sync; empty for any other
	// instance. Such an instance takes an agent of its own, but its queue
	// owns its lifecycle.
	HPCClusterID        string `gorm:"column:hpc_cluster_id;size:128"`
	HPCClusterName      string `gorm:"column:hpc_cluster_name;size:128"`
	HPCScheduler        string `gorm:"column:hpc_scheduler;size:32"`
	HPCSchedulerVersion string `gorm:"column:hpc_scheduler_version;size:32"`
	NodeID              uint   `gorm:"index"` // linked gpuworks node once agent installed
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// ProviderBootstrapToken is a legacy provider-install record retained only for
// database cleanup/migration compatibility. Current provider installs create a
// pending Node and authenticate directly with its per-node token; this table
// is not consulted by the hub.
//
// Ownership: platform.
type ProviderBootstrapToken struct {
	ID         uint   `gorm:"primaryKey"`
	TokenHash  string `gorm:"uniqueIndex;size:128"`
	ProviderID uint   `gorm:"index"`
	ExternalID string `gorm:"size:128;index"`
	NodeID     uint   `gorm:"index"`
	ExpiresAt  time.Time
	UsedAt     *time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// ProviderSSHHostKey records the trusted SSH host key fingerprint learned on
// first use for a cloud provider instance, keyed by provider kind and vendor
// instance ID so every control-plane cluster member verifies against the same
// pin across leader changes (ADR 0120 decision 9, GWKS-832).
//
// Ownership: platform.
type ProviderSSHHostKey struct {
	ID           uint   `gorm:"primaryKey"`
	ProviderKind string `gorm:"size:32;uniqueIndex:idx_provider_ssh_host_key,priority:1;not null"`
	ExternalID   string `gorm:"size:128;uniqueIndex:idx_provider_ssh_host_key,priority:2;not null"`
	Fingerprint  string `gorm:"size:128;not null"`
	// Endpoint is the host:port observed when the key was first trusted; it is
	// informational and also records the matched address when legacy
	// compshare-hostkeys.json entries are imported.
	Endpoint  string `gorm:"size:128"`
	CreatedAt time.Time
	UpdatedAt time.Time
}
