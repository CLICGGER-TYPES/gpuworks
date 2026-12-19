package enrollment

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

// ClusterStorageHeadroomPath is the member-authenticated question a member's
// enrollment listener answers with its data directory storage headroom
// (docs/adr/0109-member-serving-state.md, decision 7). It reads no database,
// so it answers while business is closed. Older members answer 404.
const ClusterStorageHeadroomPath = "/_cluster/storage-headroom"

// ClusterStorageHeadroomResponse is a member's answer: StorageHeadroom is nil
// when headroom has not been sampled yet.
type ClusterStorageHeadroomResponse struct {
	StorageHeadroom *ClusterStorageHeadroom `json:"storage_headroom,omitempty"`
}

// ClusterStorageHeadroom is one member's data directory headroom snapshot.
type ClusterStorageHeadroom struct {
	Level          string    `json:"level"`
	AvailableBytes int64     `json:"available_bytes"`
	TotalBytes     int64     `json:"total_bytes"`
	RequiredBytes  int64     `json:"required_bytes"`
	CriticalBytes  int64     `json:"critical_bytes"`
	SampledAt      time.Time `json:"sampled_at"`
}

// ErrStorageHeadroomQuestionUnknown is returned when a member answers 404 to
// the storage headroom question (an older program).
var ErrStorageHeadroomQuestionUnknown = errors.New("the member does not know the storage headroom question")

// ClusterStorageHeadroom asks the member behind this client for its data
// directory storage headroom, authenticated with the caller's member
// certificate.
func (c *Client) ClusterStorageHeadroom(ctx context.Context, certificate, key []byte, expectedPeer string) (*ClusterStorageHeadroom, error) {
	data, _, err := c.memberRequestForPeerWithBodyAndKey(ctx, certificate, key, ClusterStorageHeadroomPath, []byte("{}"), 16<<10, expectedPeer, http.StatusOK)
	var status *StatusError
	if errors.As(err, &status) && status.Code == http.StatusNotFound {
		return nil, ErrStorageHeadroomQuestionUnknown
	}
	if err != nil {
		return nil, err
	}
	var response ClusterStorageHeadroomResponse
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, errors.New("storage headroom answer rejected")
	}
	if response.StorageHeadroom != nil {
		switch response.StorageHeadroom.Level {
		case "ok", "low", "critical":
		default:
			return nil, errors.New("storage headroom answer rejected")
		}
		if response.StorageHeadroom.TotalBytes <= 0 || response.StorageHeadroom.AvailableBytes < 0 {
			return nil, errors.New("storage headroom answer rejected")
		}
	}
	return response.StorageHeadroom, nil
}
