// Package recmodel defines pure value projections, recovery phase constants,
// and sentinel errors shared between the store's recovery repository adapter
// and recovery. It imports nothing from this repository.
package recmodel

import (
	"errors"
	"time"
)

// ErrNotFound is returned when a linked provider instance does not exist.
var ErrNotFound = errors.New("not found")

// Node connection states inspected by out-of-band recovery.
const (
	NodeStateOnline     = "online"
	NodeStateConnecting = "connecting"
)

// Out-of-band recovery phases persisted on a node.
const (
	PhaseProbing       = "probing"
	PhaseArtifactCheck = "artifact_check"
	PhaseUploading     = "uploading"
	PhaseVerifying     = "verifying"
	PhaseReplacing     = "replacing"
	PhaseRestarting    = "restarting"
	PhaseReinstalling  = "reinstalling"
	PhaseReconnecting  = "reconnecting"
	PhaseUnreachable   = "unreachable"
	PhaseBlocked       = "recovery_blocked"
	PhaseStopped       = "stopped"
	PhaseProbeFailed   = "probe_failed"
)

// StoppedProviderInstanceGone is the recovery error recorded when a node's
// vendor instance has been released.
const StoppedProviderInstanceGone = "provider instance no longer exists"

// RecoveryError is the last out-of-band recovery failure recorded on a node.
type RecoveryError struct {
	Code    string
	Message string
}

// Node is the node projection needed by out-of-band SSH recovery.
type Node struct {
	ID                  uint
	UUID                string
	State               string
	ServerURL           string
	Token               string
	ConnectMode         string
	ServerDialListen    string
	ServerDialAddress   string
	InstallDir          string
	RuntimeDriver       string
	RuntimePreference   string
	RuntimeFallbackFrom string
	RecoveryPhase       string
	RecoveryAttempts    int
	LastRecoveryError   string
	HasSSHCredential    bool
	LastSeenAt          *time.Time
	LastProbeAt         *time.Time
}

// HasJoined reports whether the node has ever joined: the server accepted a
// session of its agent, which recorded when it was seen and moved it out of
// connecting for good.
func (n Node) HasJoined() bool {
	return n.LastSeenAt != nil && n.State != NodeStateConnecting
}

// SSHCredential is the clear-text SSH endpoint stored for a node.
type SSHCredential struct {
	Host string
	Port int
	User string
}

// SSHSecrets holds decrypted SSH authentication secrets for a node.
type SSHSecrets struct {
	Password      string
	PrivateKeyPEM string
}

// ProviderInstance links a node to its cloud provider instance.
type ProviderInstance struct {
	ProviderID uint
	ExternalID string
}

// PlatformSSHKey holds the public metadata of the platform SSH key.
type PlatformSSHKey struct {
	PublicKey   string
	Fingerprint string
}
