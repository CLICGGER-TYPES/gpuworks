// Package upgrademodel holds the store-free value types, sentinel errors, and
// narrow persistence interface shared between internal/server/agentupgrade and
// internal/server/store.
package upgrademodel

import (
	"errors"
	"slices"
	"time"
)

var (
	ErrNotFound       = errors.New("not found")
	ErrConflict       = errors.New("another agent upgrade batch still has nodes queued")
	ErrRequestChanged = errors.New("idempotency key was used for a different upgrade request")
)

// Run is the store-free projection of an agent upgrade batch.
type Run struct {
	ID                 uint
	RequestedBy        string
	CreatedAt          time.Time
	IdempotencyKey     string
	RequestFingerprint string
	TargetVersion      string
	SourceRunID        uint
	StopRequestedAt    *time.Time
	StopRequestedBy    string
	PauseReason        string
	InterruptedReason  string
}

// slotPhases are the stages of an attempt in flight: draining the node it is
// about to upgrade, transferring, waiting for its registration, or observed
// after a restart.
var slotPhases = []string{"draining", "transferring", "waiting_registration", "observing_recovery"}

// Item is the store-free projection of one node's upgrade attempt.
type Item struct {
	ID                uint
	RunID             uint
	NodeUUID          string
	Name              string
	FromVersion       string
	OS                string
	Arch              string
	Transport         string
	ArtifactName      string
	ArtifactSHA256    string
	ArtifactSize      int64
	Phase             string
	Reason            string
	Error             string
	BaselineSessionID string
	StartedAt         *time.Time
	DeadlineAt        *time.Time
	FinishedAt        *time.Time
	RegisteredAt      *time.Time
	ObservedVersion   string
	VerifiedAt        *time.Time
	VerifiedBy        string
	VerificationCode  string
	VerificationNote  string
}

// SlotPhases are the in-flight stages, for a query over them.
func SlotPhases() []string { return slices.Clone(slotPhases) }

// InFlight reports whether the attempt is in an in-flight stage.
func (i Item) InFlight() bool {
	for _, p := range slotPhases {
		if i.Phase == p {
			return true
		}
	}
	return false
}

// HoldsSlot reports whether the attempt holds an upgrade slot at heldSince
// (platform occupancy, ADR 0090 decision 1): in flight, or unconfirmed at
// heldSince or later and not verified since.
func (i Item) HoldsSlot(heldSince time.Time) bool {
	return i.InFlight() || (i.Phase == "unconfirmed" && i.VerifiedAt == nil && i.FinishedAt != nil && !i.FinishedAt.Before(heldSince))
}

// Slots is the claim concurrency rule passed to ClaimAgentUpgrade / ClaimAgentUpgradeDrain.
type Slots struct {
	Limit     int
	RunLimit  int
	HeldSince time.Time
	Conflicts []string
}

// Node is the narrow node projection agentupgrade inspects.
type Node struct {
	ID            uint
	UUID          string
	Name          string
	Hostname      string
	AgentVersion  string
	OS            string
	Arch          string
	ConnectMode   string
	KubeClusterID uint
}

// Instance is the narrow instance projection drain planning inspects.
type Instance struct {
	DeploymentID uint
	UUID         string
	State        string
	Headless     bool
	APIPort      int
}

// DeploymentOnNode pairs a deployment ID with a node UUID serving it.
type DeploymentOnNode struct {
	DeploymentID uint
	NodeUUID     string
}

// Store is the persistence surface agentupgrade requires.
type Store interface {
	AgentUpgradeRun(id uint) (*Run, error)
	AgentUpgradeRuns() ([]Run, error)
	AgentUpgradeItems(runID uint) ([]Item, error)
	AgentUpgradeItem(runID uint, uuid string) (*Item, error)
	AgentUpgradeSlotHolders(heldSince time.Time) ([]Item, error)
	CreateAgentUpgrade(run *Run, items []Item, now time.Time) (*Run, error)
	ClaimAgentUpgrade(itemID uint, session string, now, deadline time.Time, slots Slots) (bool, error)
	ClaimAgentUpgradeDrain(itemID uint, now time.Time, slots Slots) (bool, error)
	RequeueAgentUpgradeDrain(itemID uint) (bool, error)
	AgentUpgradeRunsWithSuccess(runIDs []uint) (map[uint]bool, error)
	UpdateAgentUpgradeItem(id uint, from []string, values map[string]any) (bool, error)
	PauseAgentUpgrade(id uint, reason string) error
	StopAgentUpgrade(id uint, now time.Time, actor string) error
	VerifyAgentUpgrade(id uint, at time.Time, by, code, note string) (bool, error)
	RecoverAgentUpgrades(target string) error
	AgentUpgradePendingItems() ([]Item, error)
	AgentUpgradeQueuedBlocker() (*Item, error)
	InterruptAgentUpgrade(id uint, reason string) error
	PruneAgentUpgrades(keep int) error

	UpgradeNodes() ([]Node, error)
	NodesForAgentUpgrade() ([]Node, error)
	NodeByUUID(uuid string) (*Node, error)
	ExistingNodeUUIDs(uuids []string) (map[string]bool, error)
	InstancesForNode(nodeID uint) ([]Instance, error)
	DeploymentsOnNodes(uuids []string) (pairs []DeploymentOnNode, unreadable []uint, err error)
}
