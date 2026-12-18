package enrollment

import (
	"context"
	"errors"
	"strconv"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

const (
	// BaselinePath exports the paginated join baseline before StartClusterRaft
	// (ADR 0137 decision 19).
	BaselinePath = "/_cluster/baseline"
	// ReplacementPath drives one-shot member replacement Step 1 and Step 2
	// (ADR 0137 decision 22).
	ReplacementPath = "/_cluster/replacement"
)

// maxBaselinePageResponse bounds a single 10,000-item /_cluster/baseline page
// (~7 MiB worst case) with generous headroom while still bounding memory.
const maxBaselinePageResponse int64 = 16 << 20

// FetchBaselinePage calls POST /_cluster/baseline for one page of baseline
// items using the joiner's member certificate.
func (c *Client) FetchBaselinePage(ctx context.Context, certificatePEM, keyPEM []byte, cursor string) (dto.ClusterBaselineResponse, error) {
	var out dto.ClusterBaselineResponse
	err := c.postMemberJSONWithLimit(ctx, certificatePEM, keyPEM, BaselinePath,
		dto.ClusterBaselineRequest{Cursor: cursor}, &out, maxBaselinePageResponse)
	return out, err
}

// RequestClusterReplacement calls POST /_cluster/replacement with the joiner's
// decimal Raft node ID.
func (c *Client) RequestClusterReplacement(ctx context.Context, certificatePEM, keyPEM []byte, ownID uint64) (dto.ClusterReplacementResponse, error) {
	var out dto.ClusterReplacementResponse
	if ownID == 0 {
		return out, errors.New("own_id must be positive")
	}
	err := c.postMemberJSON(ctx, certificatePEM, keyPEM, ReplacementPath,
		dto.ClusterReplacementRequest{OwnID: strconv.FormatUint(ownID, 10)}, &out)
	return out, err
}
