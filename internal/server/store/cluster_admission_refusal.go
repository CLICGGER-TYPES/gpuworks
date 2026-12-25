package store

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// ClusterAdmissionRefusal is ErrClusterAdmissionRejected that says whose
// admission the database refused. One grant covers several members' keys,
// and a refusal of one of them is a verdict on that member only.
type ClusterAdmissionRefusal = materialmodel.ClusterAdmissionRefusal

// refusedKey names key on an admission refusal that does not yet say whose
// it is; any other error is returned as it is.
func refusedKey(err error, key string) error {
	if err == nil || !errors.Is(err, ErrClusterAdmissionRejected) {
		return err
	}
	var named *ClusterAdmissionRefusal
	if errors.As(err, &named) {
		return err
	}
	return &ClusterAdmissionRefusal{Key: key}
}
