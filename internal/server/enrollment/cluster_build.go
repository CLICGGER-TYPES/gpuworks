package enrollment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// ClusterBuildPath is the member-authenticated question a member's enrollment
// listener answers with its executable build and whether its business
// generation is currently open (ADR 0151 decision 6). It reads only in-memory
// process state, never the database, so it answers while business is closed. A
// member that predates the question answers 404.
const ClusterBuildPath = "/_cluster/build"

// ClusterBuildResponse is one member's build identity and whether a business
// generation is currently active or draining on it.
type ClusterBuildResponse struct {
	Build        string `json:"build"`
	BusinessOpen bool   `json:"business_open"`
}

// maxClusterBuildResponse bounds a member build answer.
const maxClusterBuildResponse = 4 << 10

// ErrClusterBuildQuestionUnknown is returned when a member answers the build
// question with 404: its executable predates the question, so its build is
// unknown and cannot be assumed to match the caller's build.
var ErrClusterBuildQuestionUnknown = errors.New("the member does not know the cluster build question")

// AskClusterBuild asks the member at origin for its executable build and
// business state. client carries this member's certificate and pins the peer's
// key; origin is the peer's canonical enrollment origin.
func AskClusterBuild(ctx context.Context, client *http.Client, origin string) (ClusterBuildResponse, error) {
	if client == nil || !canonicalEnrollmentOrigin(origin) {
		return ClusterBuildResponse{}, errors.New("the cluster build question requires a member client and an enrollment origin")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+ClusterBuildPath, bytes.NewReader([]byte("{}")))
	if err != nil {
		return ClusterBuildResponse{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return ClusterBuildResponse{}, err
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return ClusterBuildResponse{}, ErrClusterBuildQuestionUnknown
	default:
		return ClusterBuildResponse{}, &StatusError{Code: response.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxClusterBuildResponse+1))
	if err != nil || len(data) > maxClusterBuildResponse {
		return ClusterBuildResponse{}, errors.New("cluster build answer rejected")
	}
	var answer ClusterBuildResponse
	if err := json.Unmarshal(data, &answer); err != nil {
		return ClusterBuildResponse{}, errors.New("cluster build answer rejected")
	}
	answer.Build = strings.TrimSpace(answer.Build)
	if answer.Build == "" {
		return ClusterBuildResponse{}, errors.New("cluster build answer rejected")
	}
	return answer, nil
}
