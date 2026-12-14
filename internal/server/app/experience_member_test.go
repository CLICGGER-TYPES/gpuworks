package app

import (
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api"
)

// A member of a control plane cluster offers no experience environment: the
// four routes answer 409 EXPERIENCE_CLUSTER_MEMBER, whatever the body, and
// nothing starts (ADR 0120 decision 6.5).
func TestAClusterMemberRefusesTheExperienceEnvironment(t *testing.T) {
	base, _ := perMemberApp(t, &recordingRuntime{member: true})
	token := login(t, base)
	for _, req := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/experience", ""},
		{http.MethodPut, "/api/v1/experience/enabled", `{"enabled":true}`},
		{http.MethodPost, "/api/v1/experience/reset", ""},
		{http.MethodPost, "/api/v1/experience/password", ""},
	} {
		var body []byte
		if req.body != "" {
			body = []byte(req.body)
		}
		code, got := status(t, req.method, base+req.path, token, body)
		if code != http.StatusConflict || !containsCode(got, api.ErrorExperienceClusterMember) {
			t.Fatalf("%s %s = %d %s", req.method, req.path, code, got)
		}
	}

	// Console manifest must also report experience_available as false so the
	// settings page skips GET /api/v1/experience without probing it.
	code, manifest := status(t, http.MethodGet, base+"/api/v1/console/manifest", token, nil)
	if code != http.StatusOK || strings.Contains(string(manifest), `"experience_available":true`) {
		t.Fatalf("GET /api/v1/console/manifest = %d %s", code, manifest)
	}
}

// A single server keeps what it had: the launcher where the build carries an
// agent for this platform, otherwise 404 EXPERIENCE_UNAVAILABLE, never the
// cluster refusal.
func TestASingleServerDoesNotRefuseTheExperienceEnvironment(t *testing.T) {
	base, _ := perMemberApp(t, nil)
	token := login(t, base)
	code, got := status(t, http.MethodGet, base+"/api/v1/experience", token, nil)
	if code == http.StatusConflict || containsCode(got, api.ErrorExperienceClusterMember) {
		t.Fatalf("GET experience = %d %s", code, got)
	}
	if code != http.StatusOK && !(code == http.StatusNotFound && containsCode(got, api.ErrorExperienceUnavailable)) {
		t.Fatalf("GET experience = %d %s", code, got)
	}
}

func TestMemberExperienceIsTheRefusalOnlyOnAClusterMember(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if got := memberExperience(Config{}, &recordingRuntime{member: true}, log); got != (api.ClusterMemberExperience{}) {
		t.Fatalf("member = %#v", got)
	}
	// Without a data directory there is no launcher; the interface is nil,
	// not a typed nil the routes would call.
	for _, ha := range []haRuntime{nil, &recordingRuntime{}} {
		if got := memberExperience(Config{}, ha, log); got != nil {
			t.Fatalf("single server (ha %v) = %#v", ha, got)
		}
	}
}
