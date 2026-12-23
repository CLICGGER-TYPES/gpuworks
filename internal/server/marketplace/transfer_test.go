package marketplace

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

// The ordinary timeout covers metadata and the start of a download. The body
// may take as long as the import ticket is valid.
func TestSlowArtifactTransfer(t *testing.T) {
	l := newReleaseLab(t)
	s := l.p.catalog
	s.client.Timeout = 300 * time.Millisecond
	file := []byte(strings.Repeat("x", 64))
	// The lab checks that ordinary requests carry no nonce, so serve this
	// exchange from its own handler.
	var mode atomic.Value
	var enabled atomic.Bool
	enabled.Store(true)
	s.enabled = enabled.Load
	server := newTransferServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/grants") {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"grant":"opaque-test-token-000001","expires_at":"` + testNow.Add(time.Hour).Format(time.RFC3339) + `","filename":"x.yaml","size":64}`))
			return
		}
		if mode.Load() == "silent" {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/yaml")
		w.Header().Set("X-File-SHA256", digest(file))
		w.Header().Set("Content-Length", "64")
		for i := range 4 {
			_, _ = w.Write(file[16*i : 16*(i+1)])
			_ = http.NewResponseController(w).Flush()
			if mode.Load() == "switched" && i == 1 {
				enabled.Store(false)
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(150 * time.Millisecond):
			}
			if mode.Load() == "stalled" && i == 1 {
				<-r.Context().Done()
				return
			}
		}
	})
	s.client.Transport = server.Client().Transport
	d := checkedRelease{trust: snapshot{hub: Hub{ID: "flitai", Endpoint: server.URL}}}
	d.CommunityRelease = dto.CommunityRelease{Hub: "flitai", PlanID: "P", ReleaseID: "R"}
	d.FileSHA, d.Format, d.Size = digest(file), "yaml", 64
	for _, tc := range []struct {
		mode  string
		valid time.Duration
		want  error
	}{
		{"slow", time.Minute, nil},
		{"silent", time.Minute, ErrUnavailable},
		{"stalled", 700 * time.Millisecond, ErrUnavailable},
		{"switched", time.Minute, ErrOffline},
	} {
		mode.Store(tc.mode)
		started := time.Now()
		data, _, err := s.acquire(t.Context(), d, []string{}, testNow.Add(tc.valid), false)
		if !errors.Is(err, tc.want) || (err == nil) != (string(data) == string(file)) {
			t.Errorf("%s: %v", tc.mode, err)
		}
		if time.Since(started) > 20*time.Second {
			t.Errorf("%s: not bounded", tc.mode)
		}
	}
}

func newTransferServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	return server
}
