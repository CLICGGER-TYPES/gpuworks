//go:build linux && dqlite

package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// GWKS-741: a member that refuses to confirm a source's manifest logs why,
// with the code the source reads and the cause the source never sees; one
// that reached no verdict logs at info, a verdict at warn (ADR 0148
// decision 9).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialManifestRefusalsAreLoggedWithTheirCause ./internal/server/app
func TestMaterialManifestRefusalsAreLoggedWithTheirCause(t *testing.T) {
	records := func(log func(*slog.Logger)) []map[string]any {
		t.Helper()
		var out bytes.Buffer
		log(slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})))
		var got []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
			if line == "" {
				continue
			}
			var record map[string]any
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatal(err)
			}
			got = append(got, record)
		}
		return got
	}
	r := httptest.NewRequest(http.MethodPost, "/installed", nil)
	digest := strings.Repeat("a", 64)
	cause := errors.New("dl/agent holds other bytes")
	for _, c := range []struct {
		reason materialManifestRefusal
		cause  error
		level  string
		code   string
	}{
		{manifestNotInstalled, cause, "WARN", messages.ErrorMaterialManifestNotInstalled},
		{manifestInterrupted, cause, "INFO", messages.ErrorMaterialManifestInterrupted},
	} {
		got := records(func(log *slog.Logger) {
			logMaterialManifestRefusal(r, log, "installed", "source-key", digest, c.reason, c.cause)
		})
		if len(got) != 1 || got[0]["level"] != c.level || got[0]["action"] != "installed" || got[0]["code"] != c.code || got[0]["err"] != cause.Error() || got[0]["digest"] != digest {
			t.Fatalf("%s: logged %v, want one %s record with code %s and the cause", c.reason, got, c.level, c.code)
		}
		w := httptest.NewRecorder()
		refuseMaterialManifest(w, c.reason, c.cause)
		if w.Header().Get(materialManifestRefusalHeader) != c.code {
			t.Fatalf("%s: answered %s, logged %s", c.reason, w.Header().Get(materialManifestRefusalHeader), c.code)
		}
	}
	if got := records(func(*slog.Logger) {
		logMaterialManifestRefusal(r, nil, "installed", "k", digest, manifestNotInstalled, cause)
	}); len(got) != 0 {
		t.Fatalf("a member without a logger logged %v", got)
	}

	// Through the route: an installed confirmation of a manifest this member
	// never received is refused, and the refusal is logged as the source
	// reads it.
	f := newHolderGateFixture(t)
	var out bytes.Buffer
	f.receiver.SetLog(slog.New(slog.NewJSONHandler(&out, nil)))
	router := chi.NewRouter()
	registerEnrollmentMaterialReceiver(router, f.bundle, f.st, f.receiver, newMaterialRequestTracker())
	w := httptest.NewRecorder()
	router.ServeHTTP(w, holderRouteRequest(f.seed, http.MethodPost, materialManifestPath+"/"+digest+"/installed", nil))
	code := w.Header().Get(materialManifestRefusalHeader)
	if w.Code != http.StatusServiceUnavailable || code == "" {
		t.Fatalf("installed confirmation of an unreceived manifest: HTTP %d code %q, want a coded 503", w.Code, code)
	}
	if !strings.Contains(out.String(), `"msg":"cluster material manifest confirmation refused"`) || !strings.Contains(out.String(), `"action":"installed"`) || !strings.Contains(out.String(), `"code":"`+code+`"`) {
		t.Fatalf("the refusal was not logged with its code: %s", out.String())
	}
}
