package app

import "gpuworks.ai/gpuworks/internal/server/materials/materialmodel"

// admissionCloseCause names why a member's business admission was closed.
type admissionCloseCause = materialmodel.AdmissionCloseCause

const (
	closeProofCanceled    = materialmodel.CloseProofCanceled
	closeProofExpired     = materialmodel.CloseProofExpired
	closeProofRunCanceled = materialmodel.CloseProofRunCanceled
	closeProofContextEnd  = materialmodel.CloseProofContextEnd
	closeProofFailed      = materialmodel.CloseProofFailed

	closeProofStopped     = materialmodel.CloseProofStopped
	closeMemberStopping   = materialmodel.CloseMemberStopping
	closeTransportRefused = materialmodel.CloseTransportRefused
	closeOwnOriginChanged = materialmodel.CloseOwnOriginChanged
	closeMemberAbsent     = materialmodel.CloseMemberAbsent
	closeMaterialProbe    = materialmodel.CloseMaterialProbe
	closeMaterialStartup  = materialmodel.CloseMaterialStartup
	closeMaterialCheck    = materialmodel.CloseMaterialCheck
	closeMaterialPass     = materialmodel.CloseMaterialPass
	closeOriginRegistered = materialmodel.CloseOriginRegistered
	closeWriterRefused    = materialmodel.CloseWriterRefused
	closeOther            = materialmodel.CloseOther
)

var admissionCloseCauses = map[admissionCloseCause]bool{
	closeProofCanceled:    true,
	closeProofExpired:     true,
	closeProofRunCanceled: true,
	closeProofContextEnd:  true,
	closeProofFailed:      true,
	closeProofStopped:     false,
	closeMemberStopping:   false,
	closeTransportRefused: false,
	closeOwnOriginChanged: false,
	closeMemberAbsent:     false,
	closeMaterialProbe:    false,
	closeMaterialStartup:  false,
	closeMaterialCheck:    false,
	closeMaterialPass:     false,
	closeOriginRegistered: false,
	closeWriterRefused:    false,
	closeOther:            false,
}
