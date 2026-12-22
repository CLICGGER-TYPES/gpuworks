// Package catalogmodel defines pure value projections and sentinel errors
// shared between the store's image catalog repository adapter and imagecatalog.
// It imports nothing from this repository.
package catalogmodel

import (
	"errors"
	"time"
)

// ErrNotFound is returned when an image series or image row does not exist.
var ErrNotFound = errors.New("not found")

// ImageSeries is the persisted image series projection used by imagecatalog.
type ImageSeries struct {
	ID         uint
	Name       string
	Engine     string
	Purpose    string
	Framework  string
	CommonArgs string
	CommonEnv  string
	Source     string
	Notes      string
	Enabled    bool
}

// Image is the persisted image catalog entry projection used by imagecatalog.
type Image struct {
	ID                uint
	SeriesID          uint
	Name              string
	Purpose           string
	Engine            string
	EngineVersion     string
	Framework         string
	FrameworkVersion  string
	Arch              string
	ImageRef          string
	Source            string
	RegistrySources   string
	OfflineBlobSHA256 string
	AutoSelect        string
	RollingTag        bool
	SizeBytes         int64
	DownloadBytes     int64
	Deprecated        bool
	DeprecatedSince   string
	Notes             string
	Enabled           bool
	VLLMOmni          *bool
	RegistryDigest    string
	DGPUSupported     *bool
	MooncakeSupported *bool
	PDIPC             *bool
	KVMemoryTier      string
	KVDiskTier        string
	KVNeedsHMAOff     bool
	KVDiskMinKernel   string
	CreatedAt         time.Time
}
