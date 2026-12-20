package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// exportTemplate builds a fresh, importable package. An installed package
// digest can cover many unrelated models, or be absent after a YAML import.
func (a *apiHandlers) exportTemplate(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	modelID := strings.TrimSpace(q.Get("model_id"))
	if modelID == "" {
		writeProductError(w, http.StatusBadRequest, messages.ErrorInferenceTemplateModelRequired, "model_id is required", nil)
		return
	}
	source, name := q.Get("spec_source"), q.Get("spec_name")
	if source == store.CommunitySpecSource && name != "" {
		a.exportCommunityOriginal(w, r, strings.ToLower(modelID), name)
		return
	}
	snapshot, status, err := a.snapshotTemplateExport(r, modelID, source, name)
	if err != nil {
		writeErr(w, status, err)
		return
	}
	archive, err := inferencecatalog.BuildPackageArchive(snapshot.catalog, snapshot.files)
	if err != nil {
		writeErr(w, http.StatusBadRequest, catalogInvalid(err))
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

// The snapshot owns all archive inputs, including documentation and assets.
// No reads from the store or the original packages are needed to validate
// and compress it, even if another request has since retired those packages.
type templateExportSnapshot struct {
	catalog inferencecatalog.FlatCatalog
	files   map[string][]byte
}

func (a *apiHandlers) snapshotTemplateExport(r *http.Request, modelID, source, name string) (*templateExportSnapshot, int, error) {
	a.catalogWrite.Lock()
	defer a.catalogWrite.Unlock()
	row, err := a.inTenant(r).VisibleInferenceModel(a.deploymentCaller(r).Account, modelID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, http.StatusNotFound, err
		}
		return nil, http.StatusInternalServerError, err
	}
	if status, err := selectPortableSpecs(row, source, name); err != nil {
		return nil, status, err
	}
	snapshot, err := a.collectTemplateExport(row)
	if err != nil {
		return nil, http.StatusBadRequest, catalogInvalid(err)
	}
	return snapshot, 0, nil
}

func includesCommunity(row *store.InferenceModel) bool {
	return slices.ContainsFunc(row.Specs, func(s store.InferenceSpecRow) bool { return s.Source == store.CommunitySpecSource })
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

// Both cloning and exporting flatten the source dimension. Never pick
// between an identically named built-in and user spec on the user's behalf.
func selectPortableSpecs(row *store.InferenceModel, source, name string) (int, error) {
	if source == store.CommunitySpecSource || source == "" && name == "" && includesCommunity(row) {
		return http.StatusConflict, refusalManaged()
	}
	if (source != "" && source != "user" && source != "upstream") || (source == "") != (name == "") {
		return http.StatusBadRequest, productError(ErrorTemplateExportSelection, "choose a spec and its source together", nil)
	}
	if name != "" {
		i := slices.IndexFunc(row.Specs, func(s store.InferenceSpecRow) bool { return s.Source == source && s.Name == name })
		if i < 0 {
			return http.StatusNotFound, store.ErrInferenceSpecNotFound
		}
		row.Specs = row.Specs[i : i+1]
	} else if duplicateSpecNames(row.Specs) {
		return http.StatusConflict, productError(ErrorTemplateExportSelection, "select one spec when built-in and user specs share a name", nil)
	}
	return 0, nil
}

func (a *apiHandlers) collectTemplateExport(row *store.InferenceModel) (*templateExportSnapshot, error) {
	model, err := inferencecatalog.FromFlatStoreModel(*row)
	if err != nil {
		return nil, err
	}
	catalog, err := a.withComponentModels(inferencecatalog.FlatCatalog{Models: []inferencecatalog.InferenceModel{model}})
	if err != nil {
		return nil, err
	}
	files, err := a.inferenceTemplateFiles(*row, row.ModelID)
	if err != nil {
		return nil, err
	}
	return &templateExportSnapshot{catalog: catalog, files: files}, nil
}

// Installed identity includes source. The portable catalog instead requires a
// unique name within a model, so same-name variants must travel separately.
func duplicateSpecNames(specs []store.InferenceSpecRow) bool {
	seen := make(map[string]bool, len(specs))
	for _, spec := range specs {
		if seen[spec.Name] {
			return true
		}
		seen[spec.Name] = true
	}
	return false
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
