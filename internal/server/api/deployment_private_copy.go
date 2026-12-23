package api

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"strconv"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Save an executed selection under a fresh identity. Never trust a client
// to supply the launch configuration, files, private parent or release id.
func (a *apiHandlers) saveDeploymentCopy(w http.ResponseWriter, r *http.Request, raw []byte) {
	w.Header().Set("Cache-Control", "private, no-store")
	if !a.requireAction(w, r, auth.ActionDeploymentsRead) {
		return
	}
	q := r.URL.Query()
	id, err := strconv.ParseUint(q.Get("from_deployment"), 10, strconv.IntSize)
	if err != nil || id == 0 || len(q["from_deployment"]) != 1 || q.Has("overwrite") {
		writeProductError(w, http.StatusBadRequest, messages.ErrorCommunityRequest, "expected one deployment without overwrite", nil)
		return
	}
	tenant, owner := a.inTenant(r), a.deploymentCaller(r).Account
	origin, err := tenant.DeploymentProvenance(owner, uint(id))
	if err != nil {
		writeCatalogTemplateError(w, err)
		return
	}
	if origin == nil {
		writeErr(w, http.StatusNotFound, store.ErrNotFound)
		return
	}
	dep, err := tenant.Deployment(uint(id))
	if err != nil {
		writeCatalogTemplateError(w, err)
		return
	}
	key := store.DeploymentSaveKey(dep, origin)
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
	if !a.d.AuthSigner.ValidCatalogSave(r.Header.Get("X-Template-Save-Token"), owner, key, digest) {
		writeProductError(w, http.StatusConflict, messages.ErrorCommunityChanged, "deployment export changed or expired", nil)
		return
	}
	catalog, files, err := a.decodeInferenceCatalog(raw)
	if err != nil || len(catalog.Models) != 1 || len(catalog.Models[0].Specs) != 1 {
		writeCatalogTemplateError(w, store.ErrCommunityConflict)
		return
	}
	result := dto.InferenceTemplateImportResult{Models: 1}
	err = a.templateLibrary().Update(func(change *inferencecatalog.Change) error {
		model, err := a.preparePrivateModel(change, catalog, files)
		if err != nil {
			return err
		}
		result.PackageDigest, result.ModelID = change.Digest, model.ModelID
		_, err = tenant.DerivePrivate(r.Context(), owner, *model, store.PrivateParent{DeploymentID: uint(id), SaveKey: key})
		return err
	})
	if err != nil {
		a.writeCopyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// Rebase the verified assets onto the new template. No reads from another
// version's mutable catalog selection are needed.
func (a *apiHandlers) preparePrivateModel(change *inferencecatalog.Change, catalog inferencecatalog.FlatCatalog, files fs.FS) (*store.InferenceModel, error) {
	model := &catalog.Models[0]
	source := model.ModelID
	target, err := a.nextTemplateCopyID(source)
	if err != nil {
		return nil, err
	}
	model.ModelID, model.Source = target, "user"
	model.ReadmeEN, model.ReadmeZHCN = "", ""
	assets := map[string][]byte{}
	for _, asset := range model.Specs[0].Assets {
		if files == nil {
			return nil, store.ErrCommunityConflict
		}
		data, err := fs.ReadFile(files, path.Join("models", source, asset.File))
		if err != nil {
			return nil, err
		}
		assets[path.Join("models", target, asset.File)] = data
	}
	library := a.templateLibrary()
	if len(assets) > 0 {
		change.Digest, change.Created, err = library.PersistPackage(catalog, assets, "private copy")
		if err != nil {
			return nil, err
		}
	}
	models, err := library.StoreModels(catalog)
	if err != nil {
		return nil, err
	}
	change.Attach(models)
	return &models[0], nil
}
