// Package slurmmodel defines pure value projections shared between the store's
// Slurm cluster repository adapter and slurmcluster. It imports nothing from
// this repository.
package slurmmodel

import "time"

// Cluster is the Slurm cluster entry projection needed by enrollment state,
// waiting diagnosis, and list views.
type Cluster struct {
	ID                uint
	CreatedAt         time.Time
	SlurmClusterName  string
	RevokedAt         *time.Time
	ProviderID        *uint
	ProviderClusterID string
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
