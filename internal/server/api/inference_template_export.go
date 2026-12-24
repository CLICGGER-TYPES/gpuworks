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

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// exportTemplate builds a fresh, importable package. An installed package
// digest can cover many unrelated models, or be absent after a YAML import.
func (a *apiHandlers) exportTemplate(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	modelID := strings.TrimSpace(q.Get("model_id"))
	source, name := q.Get("spec_source"), q.Get("spec_name")
	if modelID != "" && source == store.CommunitySpecSource && name != "" {
		a.exportCommunityOriginal(w, r, strings.ToLower(modelID), name)
		return
	}
	snapshot, err := a.callerTemplateLibrary(r, false).Snapshot(modelID, source, name)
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

// Only the bytes verified on receipt carry the publisher's signature.
// Copy them under the catalog lock and release it before writing to the client.
func (a *apiHandlers) exportCommunityOriginal(w http.ResponseWriter, r *http.Request, modelID, name string) {
	var raw []byte
	a.catalogWrite.Lock()
	rel, err := a.d.Store.CurrentCommunitySpec(r.Context(), modelID, name)
	if err == nil {
		if a.d.CatalogPackages == nil {
			err = errors.New("catalog package storage unavailable")
		} else {
			raw, err = a.d.CatalogPackages.ReadReceived(rel.ReceivedFileSHA, dto.CommunityMaxArtifactBytes)
		}
	}
	a.catalogWrite.Unlock()
	if err != nil {
		a.writeCopyError(w, r, err)
		return
	}
	typ, ext := "application/yaml", ".yaml"
	if bytes.HasPrefix(raw, []byte{0x1f, 0x8b}) {
		typ, ext = "application/gzip", ".gpuworks-catalog.tar.gz"
	}
	filename := strings.NewReplacer("/", "-", "\\", "-").Replace(rel.OriginalSpecName) + ext
	w.Header().Set("Content-Type", typ)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	_, _ = w.Write(raw)
}

func (a *apiHandlers) exportInferenceTemplatePackage(w http.ResponseWriter, r *http.Request) {
	digest := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "digest")))
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(decoded) != sha256.Size {
		writeProductError(w, http.StatusBadRequest, ErrorCatalogPackageDigestInvalid, "invalid catalog package digest", nil)
		return
	}

	managed, err := a.d.Store.IsCommunityPackage(r.Context(), digest)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if managed {
		writeErr(w, http.StatusConflict, refusalManaged())
		return
	}
	if err = a.inTenant(r).CanReadCatalogPackage(a.deploymentCaller(r).Account, digest); err != nil {
		writeErr(w, http.StatusNotFound, store.ErrNotFound)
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
