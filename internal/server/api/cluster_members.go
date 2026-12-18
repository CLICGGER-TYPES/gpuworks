package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// ClusterMembership lists the control-plane cluster's members and removes or
// replaces one (docs/adr/0137 decision 6). The server's implementation
// changes the membership only through its one membership change; these
// handlers decode, call it, and map its codes onto statuses.
type ClusterMembership interface {
	Members(context.Context) (dto.ClusterMembersResponse, error)
	Remove(context.Context, dto.ClusterMemberRemoveRequest) (dto.ClusterMembershipChangeResponse, error)
	Replace(context.Context, dto.ClusterMemberReplaceRequest) (dto.ClusterMembershipChangeResponse, error)
}

// clusterMembershipStatus is the status each membership code that refuses
// the request answers with; the membership being unavailable and a removal
// whose revocation is pending are answered by writeClusterMembershipError.
var clusterMembershipStatus = map[string]int{
	messages.ErrorClusterMemberNotFound:             http.StatusNotFound,
	messages.ErrorClusterMemberRemovalBreaksQuorum:  http.StatusConflict,
	messages.ErrorClusterMemberRemovalTooFewMembers: http.StatusConflict,
	messages.ErrorClusterMemberReplacementRefused:   http.StatusConflict,
	messages.ErrorClusterMemberRemovalSelf:          http.StatusConflict,
	messages.ErrorClusterMemberRemoveByIDRefused:    http.StatusConflict,
}

// clusterMembershipRetry is when a client the membership was unavailable to
// asks again.
const clusterMembershipRetry = proto.ConnectRetryAfterSeconds * time.Second

const clusterMembershipUnavailableText = "the cluster membership could not be read or changed now; send the same request again"

func writeClusterMembershipError(w http.ResponseWriter, err error) {
	var product *messages.ProductError
	if errors.As(err, &product) {
		if status, ok := clusterMembershipStatus[product.Code()]; ok {
			writeProductError(w, status, product.Code(), product.Error(), product.Params())
			return
		}
		if product.Code() == messages.ErrorClusterMemberRevocationPending {
			// The member left the database membership before its
			// revocation failed: only a change that was sent, and marked
			// first, ends here, so writeErr's rewrite answers it as the
			// unknown outcome with refused_code; no route registers it,
			// so it is never a 503 even without the mark (ADR 0147
			// decision 2).
			writeErr(w, http.StatusServiceUnavailable, messages.Retryable(product.Code(), clusterMembershipRetry, product.Params(), product.Error()).Wrapping(err))
			return
		}
	}
	// The membership was unavailable, or failed without a code. A refusal:
	// it stands as a 503 only while the request's write ledger is empty (a
	// read before any change; the membership change is marked before it is
	// sent), and is otherwise the unknown outcome with refused_code (ADR
	// 0147 decisions 2 and 3 B).
	text := clusterMembershipUnavailableText
	if product != nil && product.Code() == messages.ErrorClusterMembershipUnavailable {
		text = product.Error()
	}
	writeErr(w, http.StatusServiceUnavailable, messages.Retryable(messages.ErrorClusterMembershipUnavailable, clusterMembershipRetry, nil, text).Wrapping(err))
}

type clusterMembers struct {
	membership ClusterMembership
}

func (a *clusterMembers) list(w http.ResponseWriter, r *http.Request) {
	members, err := a.membership.Members(r.Context())
	if err != nil {
		writeClusterMembershipError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, members)
}

func (a *clusterMembers) remove(w http.ResponseWriter, r *http.Request) {
	var req dto.ClusterMemberRemoveRequest
	if !decodeClusterRequest(w, r, &req) {
		return
	}
	hasKey := req.KeyFingerprint != ""
	hasID := req.MemberID != ""
	if hasKey == hasID {
		writeProductError(w, http.StatusBadRequest, ErrorClusterRequestInvalid, "exactly one of key_fingerprint or member_id must be provided", nil)
		return
	}
	if hasKey && !clusterMemberKey(req.KeyFingerprint) {
		writeProductError(w, http.StatusBadRequest, ErrorClusterRequestInvalid, "key_fingerprint must be a member key fingerprint", nil)
		return
	}
	if hasID && !clusterMemberDecimalID(req.MemberID) {
		writeProductError(w, http.StatusBadRequest, ErrorClusterRequestInvalid, "member_id must be a positive decimal member identifier", nil)
		return
	}
	result, err := a.membership.Remove(r.Context(), req)
	if err != nil {
		writeClusterMembershipError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func clusterMemberDecimalID(raw string) bool {
	id, err := strconv.ParseUint(raw, 10, 64)
	return err == nil && id != 0 && strconv.FormatUint(id, 10) == raw
}

func (a *clusterMembers) replace(w http.ResponseWriter, r *http.Request) {
	var req dto.ClusterMemberReplaceRequest
	if !decodeClusterRequest(w, r, &req) {
		return
	}
	if !clusterMemberKey(req.KeyFingerprint) || !clusterMemberKey(req.ReplacementKeyFingerprint) {
		writeProductError(w, http.StatusBadRequest, ErrorClusterRequestInvalid, "key_fingerprint and replacement_key_fingerprint must be member key fingerprints", nil)
		return
	}
	result, err := a.membership.Replace(r.Context(), req)
	if err != nil {
		writeClusterMembershipError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// clusterMemberKey reports a member key fingerprint as admissions store it:
// 64 lowercase hexadecimal digits.
func clusterMemberKey(key string) bool {
	if len(key) != 64 {
		return false
	}
	for _, c := range key {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
