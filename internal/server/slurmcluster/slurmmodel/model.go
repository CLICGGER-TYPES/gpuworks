// Package slurmmodel defines pure value projections shared between the store's
// Slurm cluster repository adapter and slurmcluster. It imports nothing from
// this repository.
package slurmmodel

import (
	"errors"
	"time"
)

// Defaults of the settings an entry hands its agents.
const (
	// DefaultIdleReturnSeconds returns a card a minute after the last
	// instance on it stopped (the leaser's own default).
	DefaultIdleReturnSeconds = 60
	// DefaultPendingTimeoutSeconds is how long a placeholder job may wait for
	// Slurm to start it before the instance fails (the leaser's default).
	DefaultPendingTimeoutSeconds = 600
)

// What the store answers instead of an entry.
var (
	// ErrNotFound: no entry has this UUID or id.
	ErrNotFound = errors.New("not found")
	// ErrTokenUnknown: no entry has this enrollment token.
	ErrTokenUnknown = errors.New("unknown or revoked enrollment token")
	// ErrNameTaken refuses naming an entry after another one.
	ErrNameTaken = errors.New("another Slurm cluster entry has this name")
	// ErrSourceTaken: another entry was already made from the same cloud
	// account's HPC cluster.
	ErrSourceTaken = errors.New("an entry for this cluster already exists")
)

// Cluster is a Slurm cluster entry: its identity, its settings, and what its
// enrollment, waiting reason and views are derived from. Token is the
// enrollment token in plain text, so a Cluster is not to be logged.
type Cluster struct {
	ID                    uint
	UUID                  string
	Name                  string
	Token                 string
	CreatedAt             time.Time
	SlurmClusterName      string
	ServerURL             string
	RunAs                 string
	AccountUser           string
	InstallDir            string
	ScriptDir             string
	SbatchArgs            string
	IdleReturnSeconds     int
	PendingTimeoutSeconds int
	RevokedAt             *time.Time
	ProviderID            *uint
	ProviderClusterID     string
}

// GPUNode is one node entry reported by a Slurm agent.
type GPUNode struct {
	Name       string
	ListedOnly bool
	State      string
	Reason     string
	GPUs       int
}

// ListChange summarizes what storing a Slurm GPU node report wrote.
type ListChange struct {
	Replaced      bool
	StatesUpdated int
}

// Changed reports whether storing the report wrote any rows.
func (c ListChange) Changed() bool { return c.Replaced || c.StatesUpdated > 0 }

// NodeCounts holds enrolled and online node counts for one Slurm cluster.
type NodeCounts struct {
	Enrolled int
	Online   int
}

// MissingNode is a listed Slurm GPU node without an online agent.
type MissingNode struct {
	ClusterID uint
	Name      string
	State     string
	Reason    string
	Enrolled  bool
	NodeUUID  string
}

// DeleteBlockers holds what keeps a Slurm cluster from being deleted with its nodes.
type DeleteBlockers struct {
	Online      int
	Instances   int
	Deployments int
}

// Account is a cloud account an entry can be made from.
type Account struct {
	ID         uint
	Name, Kind string
}

// Node is one enrolled node of an entry.
type Node struct {
	ID   uint
	UUID string
}

// InUseError refuses deleting an entry or one of its nodes because something
// still uses it, as whoever deletes may read it: the product code, its
// English text and its params, which name no user that caller may not see.
type InUseError struct {
	Code   string
	Text   string
	Params map[string]any
}

func (e *InUseError) Error() string { return e.Text }
