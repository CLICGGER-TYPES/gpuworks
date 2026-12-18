package enrollment

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAskClusterBuildParsesResponseAndHandlesLegacy404(t *testing.T) {
	status := http.StatusOK
	body := `{"build":"v26.12.0 abc123","business_open":false}` + "\n"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != ClusterBuildPath {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)

	got, err := AskClusterBuild(t.Context(), server.Client(), server.URL)
	if err != nil {
		t.Fatalf("AskClusterBuild = %v", err)
	}
	if got.Build != "v26.12.0 abc123" || got.BusinessOpen {
		t.Fatalf("got = %+v, want build v26.12.0 abc123 closed", got)
	}

	body = `{"build":"v26.12.0 abc123","business_open":true}`
	got, err = AskClusterBuild(t.Context(), server.Client(), server.URL)
	if err != nil || !got.BusinessOpen {
		t.Fatalf("open business answer = (%+v, %v)", got, err)
	}

	status = http.StatusNotFound
	body = "404 page not found\n"
	if _, err := AskClusterBuild(t.Context(), server.Client(), server.URL); !errors.Is(err, ErrClusterBuildQuestionUnknown) {
		t.Fatalf("404 error = %v, want ErrClusterBuildQuestionUnknown", err)
	}

	status = http.StatusOK
	body = `{"build":"   ","business_open":false}`
	if _, err := AskClusterBuild(t.Context(), server.Client(), server.URL); err == nil {
		t.Fatal("empty build should be rejected")
	}
}
