// Package transfermodel defines the pure value projections and sentinel errors
// shared between the store's transfer repository adapter and imagetransfer.
// It imports nothing from this repository.
package transfermodel

import (
	"errors"
	"time"
)

const (
	ImageStateAbsent  = "absent"
	ImageStatePulling = "pulling"
	ImageStatePresent = "present"
	ImageStateSyncing = "syncing"
	ImageStateFailed  = "failed"
)

// ErrNotFound is returned when an image, node, or image-node ledger row does
// not exist.
var ErrNotFound = errors.New("not found")

// Image is the catalog image projection needed by transfer orchestration.
type Image struct {
	ID       uint
	ImageRef string
}

// Node is the node projection needed by transfer orchestration.
type Node struct {
	ID          uint
	UUID        string
	DisplayName string
}

// ImageNode is the per-node image ledger row projection manipulated by
// transfer orchestration.
type ImageNode struct {
	RuntimeSizeBytes  *int64
	ID                uint
	ImageVersionID    uint
	ImageID           uint
	NodeID            uint
	State             string
	SizeBytes         int64
	TransferredBytes  int64
	RateBPS           int64
	RateLimitKiB      int64
	LastRateLimitKiB  int64
	TransferID        string
	LastTransferID    string
	TransferErrorCode string
	SourceNodeID      uint
	Source            string
	Message           string
	ImageDigestID     string
	CreatedAt         time.Time
	UpdatedAt         time.Time
}
