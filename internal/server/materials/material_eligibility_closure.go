//go:build linux && dqlite

package materials

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func (e *Eligibility) noteCloseCauseLocked(cause materialmodel.AdmissionCloseCause) {
	switch cause {
	case materialmodel.CloseWriterRefused, materialmodel.CloseTransportRefused, materialmodel.CloseMemberAbsent:
		e.membershipClose = cause
		e.managementClose = cause
	case materialmodel.CloseMaterialCheck, materialmodel.CloseMaterialStartup, materialmodel.CloseMaterialProbe, materialmodel.CloseMaterialPass, materialmodel.CloseOwnOriginChanged:
		e.managementClose = cause
	}
}

// MembershipCloseReason reports why this member is closed for membership
// reasons (not admitted or admission revoked), or "" otherwise.
func (e *Eligibility) MembershipCloseReason() string {
	if e == nil {
		return ""
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	switch e.refusal {
	case materialmodel.RefusalMemberRevoked, materialmodel.RefusalIdentityConflict:
		return e.refusal
	}
	return string(e.membershipClose)
}

// ManagementCloseReason reports why this member's management plane is closed
// for membership or own-trust-root reasons (ADR 0109 decision 19), or "" when
// the management plane stays open.
func (e *Eligibility) ManagementCloseReason() string {
	if e == nil {
		return ""
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	switch e.refusal {
	case materialmodel.RefusalMemberRevoked, materialmodel.RefusalIdentityConflict:
		return e.refusal
	}
	return string(e.managementClose)
}

// NewHolderStatus is a holder route's refusal (ADR 0148 decision 1): a 503
// carries only the code the answer gave, a closing code of the holder
// (closingMaterialRefusal) or none, never one read into it.
func NewHolderStatus(response *http.Response, text string) *ReceiverStatus {
	status := NewReceiverStatus(response, text)
	if response.StatusCode == http.StatusServiceUnavailable {
		status.code, status.text = "", text
		if code := response.Header.Get(ManifestRefusalHeader); closingMaterialRefusal(code) {
			status.code = code
			status.text += " " + code
		}
	}
	return status
}

func NewMaterialHolderStatus(response *http.Response, text string) *ReceiverStatus {
	return NewHolderStatus(response, text)
}

func closingMaterialRefusal(code string) bool {
	switch code {
	case messages.ErrorClusterDataSuperseded, messages.ErrorClusterClockSkew, messages.ErrorClusterUnavailable:
		return true
	}
	return false
}
