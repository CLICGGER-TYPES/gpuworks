package enrollment

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

const (
	// AdmissionMemberIDPath records a joining member's Raft node ID on its
	// admission row before StartClusterRaft (ADR 0137 decision 19).
	AdmissionMemberIDPath = "/_cluster/admission/member-id"
	// ClearAddressPath asks the leader to remove a stale revoked/unbound Raft
	// member occupying the caller's admitted address (ADR 0137 decision 19).
	ClearAddressPath = "/_cluster/members/clear-address"
	// MemberLeavePath asks the leader to remove the calling non-voting member
	// from Raft and revoke its admission (ADR 0137 decision 20).
	MemberLeavePath = "/_cluster/members/leave"
)

// RecordAdmissionMemberID calls POST /_cluster/admission/member-id with the
// caller's member certificate and decimal Raft member ID string.
func (c *Client) RecordAdmissionMemberID(ctx context.Context, certificatePEM, keyPEM []byte, memberID uint64) (dto.ClusterAdmissionMemberIDResponse, error) {
	var out dto.ClusterAdmissionMemberIDResponse
	if memberID == 0 {
		return out, errors.New("member_id must be positive")
	}
	err := c.postMemberJSON(ctx, certificatePEM, keyPEM, AdmissionMemberIDPath,
		dto.ClusterAdmissionMemberIDRequest{MemberID: strconv.FormatUint(memberID, 10)}, &out)
	return out, err
}

// ClearClusterAddress calls POST /_cluster/members/clear-address on the target
// member's enrollment listener.
func (c *Client) ClearClusterAddress(ctx context.Context, certificatePEM, keyPEM []byte, memberID uint64) (dto.ClusterClearAddressResponse, error) {
	var out dto.ClusterClearAddressResponse
	if memberID == 0 {
		return out, errors.New("member_id must be positive")
	}
	err := c.postMemberJSON(ctx, certificatePEM, keyPEM, ClearAddressPath,
		dto.ClusterClearAddressRequest{MemberID: strconv.FormatUint(memberID, 10)}, &out)
	return out, err
}

// LeaveClusterMembership calls POST /_cluster/members/leave on the target
// member's enrollment listener.
func (c *Client) LeaveClusterMembership(ctx context.Context, certificatePEM, keyPEM []byte, ownID uint64) (dto.ClusterMemberLeaveResponse, error) {
	var out dto.ClusterMemberLeaveResponse
	if ownID == 0 {
		return out, errors.New("own_id must be positive")
	}
	err := c.postMemberJSON(ctx, certificatePEM, keyPEM, MemberLeavePath,
		dto.ClusterMemberLeaveRequest{OwnID: strconv.FormatUint(ownID, 10)}, &out)
	return out, err
}

const defaultMemberJSONLimit int64 = 256 << 10

func (c *Client) postMemberJSON(ctx context.Context, certificatePEM, keyPEM []byte, path string, reqBody, respOut any) error {
	return c.postMemberJSONWithLimit(ctx, certificatePEM, keyPEM, path, reqBody, respOut, defaultMemberJSONLimit)
}

func (c *Client) postMemberJSONWithLimit(ctx context.Context, certificatePEM, keyPEM []byte, path string, reqBody, respOut any, maxResponse int64) error {
	if maxResponse <= 0 {
		maxResponse = defaultMemberJSONLimit
	}
	pair, err := tls.X509KeyPair(certificatePEM, keyPEM)
	if err != nil || len(pair.Certificate) != 1 {
		return errors.New("inter-member request requires one member certificate and its private key")
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return err
	}
	transport := c.http.Transport.(*http.Transport).Clone()
	transport.TLSClientConfig = transport.TLSClientConfig.Clone()
	transport.TLSClientConfig.Certificates = []tls.Certificate{pair}
	defer transport.CloseIdleConnections()
	client := *c.http
	client.Transport = transport
	endpoint := strings.TrimSuffix(c.endpoint, certificatePath) + path
	response, err := doWithConnRetry(ctx, &client, func(reqCtx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return parseEnrollmentStatusError(response)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponse+1))
	if err != nil || int64(len(data)) > maxResponse {
		return errors.New("inter-member response is incomplete or too large")
	}
	if respOut == nil {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(respOut); err != nil {
		return errors.New("invalid inter-member response")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("trailing inter-member response")
	}
	return nil
}
