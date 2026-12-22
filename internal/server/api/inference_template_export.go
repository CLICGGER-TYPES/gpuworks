package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
)

// exportTemplate builds a fresh, importable package. An installed package
// digest can cover many unrelated models, or be absent after a YAML import.
func (a *apiHandlers) exportTemplate(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	modelID := strings.TrimSpace(q.Get("model_id"))
	source, name := q.Get("spec_source"), q.Get("spec_name")
	snapshot, err := a.templateLibrary().Snapshot(modelID, source, name)
	if err != nil {
		writeTemplateLibraryErr(w, err)
		return
	}
	archive, err := snapshot.Archive()
	if err != nil {
		writeTemplateLibraryErr(w, err)
		return
	}
	filename := modelID
	if name != "" {
		filename += "-" + source + "-" + name
	}
	filename = strings.NewReplacer("/", "-", "\\", "-").Replace(filename)
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename + ".gpuworks-catalog.tar.gz"}))
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(archive)))
	_, _ = w.Write(archive)
}

func (a *apiHandlers) exportInferenceTemplatePackage(w http.ResponseWriter, r *http.Request) {
	digest := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "digest")))
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(decoded) != sha256.Size {
		writeProductError(w, http.StatusBadRequest, ErrorCatalogPackageDigestInvalid, "invalid catalog package digest", nil)
		return
	}

	var archive bytes.Buffer
	if a.d.CatalogPackages == nil {
		err = errors.New("catalog package storage is unavailable")
	} else {
		err = a.d.CatalogPackages.PackContext(r.Context(), digest, &archive)
	}
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="gpuworks-catalog-%s.gpuworks-catalog.tar.gz"`, digest[:12]))
	w.Header().Set("ETag", `"`+digest+`"`)
	w.Header().Set("Content-Length", strconv.Itoa(archive.Len()))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(archive.Bytes())
}
