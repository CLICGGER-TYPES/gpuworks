package enrollment

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

// ClusterMemberRoutePath is the member-authenticated question a member's
// enrollment listener answers with its own verdict on the member route to the
// database leader (docs/adr/0106-follower-readiness-follows-the-forward-path.md).
// It reads the process's existing verdict without probing anything new, and
// answers even while business is closed. Older members answer 404.
const ClusterMemberRoutePath = "/_cluster/member-route"

// ClusterMemberRouteResponse is a member's answer: MemberRoute is nil when the
// member leads or has not yet recorded a verdict on a leader's member route.
type ClusterMemberRouteResponse struct {
	MemberRoute *ClusterMemberRoute `json:"member_route,omitempty"`
}

// ClusterMemberRoute is one member's current verdict on its member route to
// LeaderID, taken directly from the verdict that drives readyz and forwarding.
type ClusterMemberRoute struct {
	LeaderID     uint64     `json:"leader_id,omitempty"`
	Down         bool       `json:"down"`
	Refusal      string     `json:"refusal,omitempty"`
	Failures     int        `json:"failures,omitempty"`
	FailingSince *time.Time `json:"failing_since,omitempty"`
}

// ErrMemberRouteQuestionUnknown is returned when a member answers 404 to the
// member route question (an older program).
var ErrMemberRouteQuestionUnknown = errors.New("the member does not know the member route question")

// ClusterMemberRoute asks the member behind this client for its current member
// route verdict, authenticated with the caller's member certificate.
func (c *Client) ClusterMemberRoute(ctx context.Context, certificate, key []byte, expectedPeer string) (*ClusterMemberRoute, error) {
	data, _, err := c.memberRequestForPeerWithBodyAndKey(ctx, certificate, key, ClusterMemberRoutePath, []byte("{}"), 16<<10, expectedPeer, http.StatusOK)
	var status *StatusError
	if errors.As(err, &status) && status.Code == http.StatusNotFound {
		return nil, ErrMemberRouteQuestionUnknown
	}
	if err != nil {
		return nil, err
	}
	var response ClusterMemberRouteResponse
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, errors.New("member route answer rejected")
	}
	if response.MemberRoute != nil && response.MemberRoute.Down && response.MemberRoute.LeaderID == 0 {
		return nil, errors.New("member route answer rejected")
	}
	return response.MemberRoute, nil
}
