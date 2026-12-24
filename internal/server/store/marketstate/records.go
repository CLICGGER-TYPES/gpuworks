// Package marketstate defines the records shared by the signed catalog
// and its persistence adapter. It has no database or transport dependencies.
package marketstate

import "time"

// Stream holds an independently versioned, signed envelope.
type Stream struct {
	HubID, Stream         string
	Revision              int64
	Digest                string
	SignedBytes           []byte
	VerifiedAt, ExpiresAt time.Time
}

// Binding fixes the signed manifest for the lifetime of a release.
type Binding struct {
	HubID, ReleaseID, ManifestSHA string
}

// InstalledVersion includes historical versions. An upgraded copy
// may still have deployments referring to a revoked previous version.
type InstalledVersion struct {
	ID                        uint
	CopyID, PlanID, ReleaseID string
	Current                   bool
}

// DeploymentAuthorization is carried from the local verifier to the write
// transaction, which must compare both the trusted heads and ticket expiry.
type DeploymentAuthorization struct {
	Deadline time.Time
	Clock    func() time.Time
	Streams  []Stream
}
