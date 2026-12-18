package app

import (
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
)

// The documentation lists every code the header can carry, in both languages.
func TestRefusalCodesAreDocumented(t *testing.T) {
	for _, page := range []string{"../../../docs/explanation/control-plane-cluster.md", "../../../docs-en/explanation/control-plane-cluster.md"} {
		raw, err := os.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		if !strings.Contains(text, businessRefusalHeader) || !strings.Contains(text, "`business_refusals`") {
			t.Fatalf("%s names neither the header nor the health field", page)
		}
		for _, code := range businessRefusalCodes {
			if !strings.Contains(text, "`"+code+"`") {
				t.Errorf("%s does not list the refusal code %s", page, code)
			}
		}
	}
}

// TestReadinessRefusalHeaderIsAListedCode guards ADR 0153 decision 6: the
// refusal code api.WriteReadiness(w, false) writes directly (without going
// through businessRefusals.mark) must be listed in businessRefusalCodes, must
// not be persistent, and must carry Retry-After.
func TestReadinessRefusalHeaderIsAListedCode(t *testing.T) {
	rec := httptest.NewRecorder()
	api.WriteReadiness(rec, false)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	code := rec.Header().Get(businessRefusalHeader)
	if !slices.Contains(businessRefusalCodes, code) {
		t.Fatalf("WriteReadiness(false) wrote refusal header %q, which is not in businessRefusalCodes", code)
	}
	if proto.RefusalPersists(code) {
		t.Fatalf("WriteReadiness(false) refusal %q must not be persistent", code)
	}
	if got := rec.Header().Get("Retry-After"); got == "" {
		t.Fatalf("WriteReadiness(false) missing Retry-After header")
	}
}
