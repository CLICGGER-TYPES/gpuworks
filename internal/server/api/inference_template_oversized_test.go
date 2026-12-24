package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/catalogtest"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const oversizedCatalogExactPackageBytes = "compressed inference catalog package exceeds 16777216 bytes"

// TestOversizedCatalogPackageIsRejectedBeforePersistence exercises the strict
// import and preflight callers plus the tolerant official reader with the
// end-of-tar exact-limit package. Every path must report the size limit without
// writing a package or catalog row.
func TestOversizedCatalogPackageIsRejectedBeforePersistence(t *testing.T) {
	archive := catalogtest.OversizedEndingAfterTar(t)
	tests := []struct {
		name   string
		status int
		call   func(h *apiHandlers, archive []byte) (int, string)
	}{
		{
			name:   "strict import",
			status: http.StatusBadRequest,
			call: func(h *apiHandlers, archive []byte) (int, string) {
				recorder := httptest.NewRecorder()
				h.importInferenceTemplates(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/inference-templates/import", bytes.NewReader(archive)))
				return recorder.Code, recorder.Body.String()
			},
		},
		{
			name:   "preflight",
			status: http.StatusOK,
			call: func(h *apiHandlers, archive []byte) (int, string) {
				recorder := httptest.NewRecorder()
				h.evaluateInferenceTemplates(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/inference-templates/evaluate", bytes.NewReader(archive)))
				return recorder.Code, recorder.Body.String()
			},
		},
		{
			name:   "tolerant official",
			status: http.StatusBadRequest,
			call: func(h *apiHandlers, archive []byte) (int, string) {
				recorder := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, "/api/v1/inference-templates/official", nil)
				h.applyOfficialInferenceCatalog(recorder, req, archive)
				return recorder.Code, recorder.Body.String()
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler, database, root := newOversizedCatalogHandler(t)
			status, body := test.call(handler, archive)
			if status != test.status || !strings.Contains(body, oversizedCatalogExactPackageBytes) {
				t.Fatalf("status/body=%d %s, want %d containing %q", status, body, test.status, oversizedCatalogExactPackageBytes)
			}
			entries, err := filepath.Glob(filepath.Join(root, "*"))
			if err != nil || len(entries) != 0 {
				t.Fatalf("package storage was written: %v err=%v", entries, err)
			}
			models, err := database.ListInferenceModels()
			if err != nil || len(models) != 0 {
				t.Fatalf("catalog rows were written: %+v err=%v", models, err)
			}
		})
	}
}

func newOversizedCatalogHandler(t *testing.T) (*apiHandlers, *store.Store, string) {
	t.Helper()
	database, err := store.Open(filepath.Join(t.TempDir(), "catalog.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	root := filepath.Join(t.TempDir(), "packages")
	packageStore, err := packages.New(root)
	if err != nil {
		t.Fatal(err)
	}
	return &apiHandlers{d: Deps{Store: database, CatalogPackages: packageStore}}, database, root
}
