package materialmodel

import "errors"

// Sentinel errors shared between the store layer and internal/server/materials.
// internal/server/store re-exports these exact error values so errors.Is works
// identically across package boundaries.
var (
	ErrClusterNotInitialized               = errors.New("cluster identity has not been initialized")
	ErrClusterIdentityConflict             = errors.New("cluster identity does not match")
	ErrClusterAdmissionRejected            = errors.New("cluster member identity or address is already bound or revoked")
	ErrMaintenanceNotServing               = errors.New("maintenance phase does not permit startup")
	ErrMaintenancePhaseChanged             = errors.New("maintenance phase revision changed")
	ErrBusinessWritesClosed                = errors.New("business writes are closed")
	ErrClusterMembershipObservationTimeout = errors.New("live cluster membership observation timed out")
	ErrClusterMembershipChanged            = errors.New("live cluster membership changed during authorization")
	ErrMaterialManifestNoMajority          = errors.New("material manifest lacks a freshly verified majority")
	ErrMaterialManifestMembershipChanged   = errors.New("material manifest membership changed since its peers were verified")
	ErrNotFound                            = errors.New("record not found")
)

// ClusterAdmissionRefusal is ErrClusterAdmissionRejected that says whose
// admission the database refused.
type ClusterAdmissionRefusal struct {
	Key string
}

func (r *ClusterAdmissionRefusal) Error() string { return ErrClusterAdmissionRejected.Error() }

// Is makes the refusal ErrClusterAdmissionRejected for every caller that
// does not ask whose it is.
func (r *ClusterAdmissionRefusal) Is(target error) bool { return target == ErrClusterAdmissionRejected }

// LocalMaterialReferenceError is a file RecordLocalMaterialReplicaReferences
// found missing or with other bytes than its digest.
type LocalMaterialReferenceError struct {
	Digest string
}

func (e *LocalMaterialReferenceError) Error() string {
	return "local material reference is missing or differs"
}
