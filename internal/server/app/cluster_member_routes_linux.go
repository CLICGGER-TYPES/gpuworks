//go:build linux && dqlite

package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/clustermembers"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// registerClusterMemberRoutes mounts the ADR 0137 decisions 19, 20 & 22
// inter-member management routes on the enrollment listener:
//   - POST /_cluster/admission/member-id
//   - POST /_cluster/members/clear-address
//   - POST /_cluster/members/leave
//   - POST /_cluster/baseline
//   - POST /_cluster/replacement
//
// All five belong to the cluster_management class (ADR 0109 decision 19):
// they stay mounted while business is closed and respect closure when set.
func registerClusterMemberRoutes(router chi.Router, bundle *enrollmentBundle, st *store.Store, svc *clustermembers.Service, receiver *materials.Receiver, closure func() *messages.Refusal) {
	if router == nil || bundle == nil || bundle.trust == nil || st == nil {
		return
	}
	baselineSessions := newBaselineSessionStore(bundle.dataDir)
	router.Post(enrollment.AdmissionMemberIDPath, func(w http.ResponseWriter, r *http.Request) {
		handleAdmissionMemberID(w, r, bundle, st, closure)
	})
	router.Post(enrollment.BaselinePath, func(w http.ResponseWriter, r *http.Request) {
		handleClusterBaseline(w, r, bundle, st, receiver, baselineSessions, closure)
	})
	if svc != nil {
		router.Post(enrollment.ClearAddressPath, func(w http.ResponseWriter, r *http.Request) {
			handleClearAddress(w, r, bundle, svc, closure)
		})
		router.Post(enrollment.MemberLeavePath, func(w http.ResponseWriter, r *http.Request) {
			handleMemberLeave(w, r, bundle, svc, closure)
		})
		router.Post(enrollment.ReplacementPath, func(w http.ResponseWriter, r *http.Request) {
			handleMemberReplacement(w, r, bundle, svc, closure)
		})
	}
}

func authenticateMemberManagementRequest(w http.ResponseWriter, r *http.Request, bundle *enrollmentBundle, closure func() *messages.Refusal) (string, bool) {
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		writeMemberRouteProductError(w, http.StatusBadRequest, api.ErrorClusterRequestInvalid, "query parameters are not allowed", nil)
		return "", false
	}
	if closure != nil {
		if refusal := closure(); refusal != nil {
			messages.WriteRefusal(w, refusal)
			return "", false
		}
	}
	if r.TLS == nil || !r.TLS.HandshakeComplete || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 {
		writeMemberRouteProductError(w, http.StatusForbidden, api.ErrorClusterAdmissionRejected, "member client certificate is required", nil)
		return "", false
	}
	key, err := bundle.trust.VerifyMember(r.TLS.PeerCertificates[0], time.Now().UTC())
	if err != nil {
		writeMemberRouteProductError(w, http.StatusForbidden, api.ErrorClusterAdmissionRejected, "member certificate authentication rejected", nil)
		return "", false
	}
	return key, true
}

func decodeMemberRouteJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var raw json.RawMessage
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&raw); err != nil {
		writeMemberRouteProductError(w, http.StatusBadRequest, api.ErrorClusterRequestInvalid, "invalid request body", nil)
		return false
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		writeMemberRouteProductError(w, http.StatusBadRequest, api.ErrorClusterRequestInvalid, "invalid request body", nil)
		return false
	}
	if len(raw) == 0 || raw[0] != '{' {
		writeMemberRouteProductError(w, http.StatusBadRequest, api.ErrorClusterRequestInvalid, "invalid request body", nil)
		return false
	}
	strict := json.NewDecoder(bytes.NewReader(raw))
	strict.DisallowUnknownFields()
	if err := strict.Decode(target); err != nil {
		writeMemberRouteProductError(w, http.StatusBadRequest, api.ErrorClusterRequestInvalid, "invalid request body", nil)
		return false
	}
	return true
}

func parsePositiveDecimalID(raw string) (uint64, bool) {
	id, err := strconv.ParseUint(raw, 10, 64)
	return id, err == nil && id != 0 && strconv.FormatUint(id, 10) == raw
}

func handleAdmissionMemberID(w http.ResponseWriter, r *http.Request, bundle *enrollmentBundle, st *store.Store, closure func() *messages.Refusal) {
	callerKey, ok := authenticateMemberManagementRequest(w, r, bundle, closure)
	if !ok {
		return
	}
	var req dto.ClusterAdmissionMemberIDRequest
	if !decodeMemberRouteJSON(w, r, &req) {
		return
	}
	memberID, valid := parsePositiveDecimalID(req.MemberID)
	if !valid {
		writeMemberRouteProductError(w, http.StatusBadRequest, api.ErrorClusterRequestInvalid, "member_id must be a positive decimal member identifier", nil)
		return
	}
	var configured []cluster.Member
	if node, hasNode := st.ClusterMembershipNode(); hasNode {
		var err error
		configured, err = node.Members(r.Context())
		if err != nil {
			messages.WriteRefusal(w, messages.Retryable(api.ErrorClusterUnavailable, proto.ConnectRetryAfterSeconds*time.Second, nil, "cluster membership is unavailable"))
			return
		}
	}
	if err := st.SetClusterAdmissionMemberID(r.Context(), bundle.info.ClusterID, callerKey, memberID, configured); err != nil {
		writeInterMemberError(w, err)
		return
	}
	writeMemberRouteJSON(w, http.StatusOK, dto.ClusterAdmissionMemberIDResponse{
		KeyFingerprint: callerKey,
		MemberID:       req.MemberID,
	})
}

func handleClearAddress(w http.ResponseWriter, r *http.Request, bundle *enrollmentBundle, svc *clustermembers.Service, closure func() *messages.Refusal) {
	callerKey, ok := authenticateMemberManagementRequest(w, r, bundle, closure)
	if !ok {
		return
	}
	var req dto.ClusterClearAddressRequest
	if !decodeMemberRouteJSON(w, r, &req) {
		return
	}
	memberID, valid := parsePositiveDecimalID(req.MemberID)
	if !valid {
		writeMemberRouteProductError(w, http.StatusBadRequest, api.ErrorClusterRequestInvalid, "member_id must be a positive decimal member identifier", nil)
		return
	}
	if err := svc.ClearAddress(r.Context(), callerKey, memberID); err != nil {
		writeInterMemberError(w, err)
		return
	}
	writeMemberRouteJSON(w, http.StatusOK, dto.ClusterClearAddressResponse{
		MemberID: req.MemberID,
		Removed:  true,
	})
}

func handleMemberLeave(w http.ResponseWriter, r *http.Request, bundle *enrollmentBundle, svc *clustermembers.Service, closure func() *messages.Refusal) {
	callerKey, ok := authenticateMemberManagementRequest(w, r, bundle, closure)
	if !ok {
		return
	}
	var req dto.ClusterMemberLeaveRequest
	if !decodeMemberRouteJSON(w, r, &req) {
		return
	}
	ownID, valid := parsePositiveDecimalID(req.OwnID)
	if !valid {
		writeMemberRouteProductError(w, http.StatusBadRequest, api.ErrorClusterRequestInvalid, "own_id must be a positive decimal member identifier", nil)
		return
	}
	if err := svc.Leave(r.Context(), callerKey, ownID); err != nil {
		writeInterMemberError(w, err)
		return
	}
	writeMemberRouteJSON(w, http.StatusOK, dto.ClusterMemberLeaveResponse{
		MemberID: req.OwnID,
		Left:     true,
	})
}

func handleMemberReplacement(w http.ResponseWriter, r *http.Request, bundle *enrollmentBundle, svc *clustermembers.Service, closure func() *messages.Refusal) {
	callerKey, ok := authenticateMemberManagementRequest(w, r, bundle, closure)
	if !ok {
		return
	}
	var req dto.ClusterReplacementRequest
	if !decodeMemberRouteJSON(w, r, &req) {
		return
	}
	ownID, valid := parsePositiveDecimalID(req.OwnID)
	if !valid {
		writeMemberRouteProductError(w, http.StatusBadRequest, api.ErrorClusterRequestInvalid, "own_id must be a positive decimal member identifier", nil)
		return
	}
	resp, err := svc.AdvanceReplacement(r.Context(), callerKey, ownID, time.Now().UTC())
	if err != nil {
		writeInterMemberError(w, err)
		return
	}
	writeMemberRouteJSON(w, http.StatusOK, resp)
}

func writeInterMemberError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrClusterAdmissionRejected) || errors.Is(err, clustermembers.ErrAdmissionRejected) {
		writeMemberRouteProductError(w, http.StatusForbidden, api.ErrorClusterAdmissionRejected, "cluster admission rejected", nil)
		return
	}
	var pe *messages.ProductError
	if errors.As(err, &pe) {
		if pe.Code() == messages.ErrorMaterialReadForbidden {
			w.Header().Set(materials.ManifestRefusalHeader, messages.ErrorMaterialReadForbidden)
			writeMemberRouteProductError(w, http.StatusForbidden, pe.Code(), pe.Error(), pe.Params())
			return
		}
		switch pe.Code() {
		case messages.ErrorClusterNotLeader,
			messages.ErrorClusterAdmissionMemberIDConflict,
			messages.ErrorClusterAdmissionMemberIDInUse,
			messages.ErrorClusterAddressClearRefused,
			messages.ErrorClusterMemberOwnIDMismatch,
			messages.ErrorClusterMemberLeaveStillVoting,
			messages.ErrorClusterMemberRemovalBreaksQuorum,
			messages.ErrorClusterMemberRemovalTooFewMembers,
			messages.ErrorClusterMemberRemovalSelf,
			messages.ErrorClusterReplacementInProgress,
			messages.ErrorClusterMemberReplacementRefused:
			writeMemberRouteProductError(w, http.StatusConflict, pe.Code(), pe.Error(), pe.Params())
			return
		}
	}
	messages.WriteRefusal(w, messages.Retryable(api.ErrorClusterUnavailable, proto.ConnectRetryAfterSeconds*time.Second, nil, "cluster membership operation is temporarily unavailable"))
}

func writeMemberRouteProductError(w http.ResponseWriter, status int, code, msg string, params map[string]any) {
	body := map[string]any{"code": code, "error": msg}
	if len(params) > 0 {
		body["params"] = params
	}
	writeMemberRouteJSON(w, status, body)
}

func writeMemberRouteJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
