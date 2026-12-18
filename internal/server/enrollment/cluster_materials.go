package enrollment

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
)

// ClusterMaterialsPath is the member-authenticated question a member's
// enrollment listener answers with its visible data-tier material gaps and
// unstable trust-root files (ADR 0148 decisions 3 and 6). It reads only the
// member's in-memory completion state, never the database, so it answers while
// business is closed. A member that predates the question answers 404.
const ClusterMaterialsPath = "/_cluster/materials"

// ClusterMaterialsResponse is a member's answer: Materials is nil while the
// member has no missing wanted data-tier files and no unstable files.
type ClusterMaterialsResponse struct {
	Materials *ClusterMemberMaterials `json:"materials,omitempty"`
}

// ClusterMemberMaterials is one member's visible material gaps (count and
// oldest missing duration per class) and unstable trust-root files per class.
type ClusterMemberMaterials struct {
	Missing  map[string]ClusterMaterialMissing `json:"missing,omitempty"`
	Unstable map[string]int                    `json:"material_unstable,omitempty"`
}

// ClusterMaterialMissing summarizes one material class's missing wanted files.
type ClusterMaterialMissing struct {
	Count         int   `json:"count"`
	OldestSeconds int64 `json:"oldest_seconds"`
}

// ErrMaterialsQuestionUnknown is returned when the member answers the
// materials question with 404: its program predates ADR 0148 decision 6.
var ErrMaterialsQuestionUnknown = errors.New("the member does not know the materials question")

// ClusterMaterials asks the member behind this client for its visible material
// gaps, authenticated with the caller's member certificate. expectedPeer, when
// not empty, is the member key fingerprint the endpoint must present.
func (c *Client) ClusterMaterials(ctx context.Context, certificate, key []byte, expectedPeer string) (*ClusterMemberMaterials, error) {
	data, _, err := c.memberRequestForPeerWithBodyAndKey(ctx, certificate, key, ClusterMaterialsPath, []byte("{}"), 32<<10, expectedPeer, http.StatusOK)
	var status *StatusError
	if errors.As(err, &status) && status.Code == http.StatusNotFound {
		return nil, ErrMaterialsQuestionUnknown
	}
	if err != nil {
		return nil, err
	}
	var response ClusterMaterialsResponse
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, errors.New("materials answer rejected")
	}
	return response.Materials, nil
}
