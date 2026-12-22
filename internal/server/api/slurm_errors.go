package api

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster"
)

// Slurm cluster codes (/slurm/clusters, /slurm/enroll), declared in package
// messages and, for the agent's enrollment, package proto.
const (
	ErrorSlurmClusterInvalid     = messages.ErrorSlurmClusterInvalid
	ErrorSlurmClusterNameTaken   = messages.ErrorSlurmClusterNameTaken
	ErrorSlurmClusterHasNodes    = messages.ErrorSlurmClusterHasNodes
	ErrorSlurmClusterSourceTaken = messages.ErrorSlurmClusterSourceTaken
	ErrorSlurmEnrollRefused      = proto.ErrorSlurmEnrollRefused
)

// writeSlurmErr answers a refusal of the entry use cases (slurmcluster) with
// the status its Kind maps to.
func writeSlurmErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch slurmcluster.KindOf(err) {
	case slurmcluster.KindInvalid:
		status = http.StatusBadRequest
	case slurmcluster.KindConflict:
		status = http.StatusConflict
	case slurmcluster.KindNotFound:
		status = http.StatusNotFound
	case slurmcluster.KindUpstream:
		status = statusProviderFailed
	}
	writeErr(w, status, err)
}
