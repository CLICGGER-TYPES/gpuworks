package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func (a *apiHandlers) cloneInferenceTemplate(w http.ResponseWriter, r *http.Request) {
	var input struct {
		SpecSource    string `json:"spec_source"`
		SpecName      string `json:"spec_name"`
		SourceModelID string `json:"source_model_id"`
		ModelID       string `json:"model_id"`
		DisplayTitle  string `json:"display_title"`
	}
	if !decodeJSONBody(w, r, &input) {
		return
	}
	var created *store.InferenceModel
	var lookupErr error
	status := http.StatusNotFound
	err := a.updateCatalog(func(change *catalogChange) error {
		tenant, owner := a.inTenant(r), a.deploymentCaller(r).Account
		source, err := tenant.VisibleInferenceModel(owner, input.SourceModelID)
		if err != nil {
			return err
		}
		status, err = selectPortableSpecs(source, input.SpecSource, input.SpecName)
		if err != nil {
			return err
		}
		modelID := strings.ToLower(strings.TrimSpace(input.ModelID))
		if modelID == "" {
			modelID, err = a.nextTemplateCopyID(source.ModelID)
			if err != nil {
				status = http.StatusInternalServerError
				return err
			}
		}
		if err := inferencecatalog.ValidateModelID(modelID); err != nil {
			status = http.StatusBadRequest
			return err
		}
		clone := templateCopy(source, modelID, input.DisplayTitle)
		change.digest, change.created, err = a.prepareInferenceTemplateClone(*source, clone)
		if err != nil {
			status = http.StatusInternalServerError
			return err
		}
		models := []store.InferenceModel{clone}
		change.attach(models)
		var parentID uint
		for _, spec := range source.Specs {
			if spec.Source != "user" {
				continue
			}
			origin, lookup := tenant.PrivateOrigin(owner, spec.ID)
			if lookup != nil && !errors.Is(lookup, store.ErrNotFound) {
				return lookup
			}
			if origin != nil {
				if len(source.Specs) != 1 {
					status = http.StatusConflict
					return refusalManaged()
				}
				parentID = origin.PrivateID
			}
		}
		if parentID != 0 {
			_, err = tenant.DerivePrivate(r.Context(), owner, models[0], store.PrivateParent{PrivateID: parentID})
		} else {
			err = tenant.ImportUserCatalog(owner, models, false)
		}
		if err != nil {
			status = catalogImportErrorStatus(err)
			return err
		}
		// The insert has committed. A failed readback cannot roll it back.
		created, lookupErr = a.d.Store.InferenceModelByModelID(modelID)
		return nil
	})
	if err != nil {
		writeErr(w, status, err)
		return
	}
	if lookupErr != nil {
		writeErr(w, http.StatusInternalServerError, lookupErr)
		return
	}
	writeJSON(w, http.StatusCreated, inferenceTemplateView(*created))
}

// Two publishers can share one catalog parent but ship different model
// facts. Re-read the digest-checked original, including its own attachments.
func (a *apiHandlers) preparePrivateCopy(change *catalogChange, rel store.CommunityRelease) (*store.InferenceModel, error) {
	if a.d.CatalogPackages == nil {
		return nil, errors.New("catalog package storage unavailable")
	}
	raw, err := a.d.CatalogPackages.ReadReceived(rel.ReceivedFileSHA, dto.CommunityMaxArtifactBytes)
	if err != nil {
		return nil, err
	}
	var catalog inferencecatalog.FlatCatalog
	var files fs.FS
	if rel.PackageDigest != "" {
		archive, err := inferencecatalog.ReadPackageArchive(bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		catalog, files = archive.Package.Catalog, archive.FS
	} else {
		catalog, err = inferencecatalog.ParseYAML(raw)
		if err != nil {
			return nil, err
		}
	}
	if len(catalog.Models) != 1 || len(catalog.Models[0].Specs) != 1 || catalog.Models[0].Specs[0].Name != rel.OriginalSpecName {
		return nil, store.ErrCommunityConflict
	}
	model := &catalog.Models[0]
	parent, err := a.d.Store.InferenceModelByID(rel.TemplateID)
	if err != nil {
		return nil, err
	}
	if parent.ModelID != model.ModelID {
		return nil, store.ErrCommunityConflict
	}
	for _, spec := range parent.Specs {
		if spec.Source == store.CommunitySpecSource && spec.Name == rel.LocalSpecName && spec.PackageDigest == rel.PackageDigest {
			model.DisplayTitle = strings.TrimSpace(model.DisplayTitle + " Copy")
			return a.preparePrivateModel(change, catalog, files)
		}
	}
	return nil, store.ErrCommunityConflict
}

func (a *apiHandlers) nextTemplateCopyID(sourceID string) (string, error) {
	id := sourceID + "-copy"
	for suffix := 2; ; suffix++ {
		_, err := a.d.Store.InferenceModelByModelID(id)
		if errors.Is(err, store.ErrNotFound) {
			return id, nil
		}
		if err != nil {
			return "", err
		}
		id = fmt.Sprintf("%s-copy-%d", sourceID, suffix)
	}
}

func templateCopy(source *store.InferenceModel, modelID, title string) store.InferenceModel {
	clone := *source
	clone.ID, clone.ModelID, clone.Source = 0, modelID, "user"
	if source.Source != "user" || clone.CloneModelKey == "" {
		clone.CloneModelKey = source.ModelID
	}
	clone.PackageDigest = ""
	clone.Specs = append([]store.InferenceSpecRow(nil), source.Specs...)
	title = strings.TrimSpace(title)
	if title != "" {
		clone.DisplayTitle = title
	} else {
		clone.DisplayTitle = strings.TrimSpace(source.DisplayTitle + " Copy")
	}
	for index := range clone.Specs {
		clone.Specs[index].ID = 0
		clone.Specs[index].ModelID = 0
	}
	return clone
}

// prepareInferenceTemplateClone materializes model-local files under the new
// model identity. A clone must not keep the source package digest: assets are
// addressed by both digest and model_id, so doing so would create a catalog
// row that previews correctly but fails only when the controller reads assets.
func (a *apiHandlers) prepareInferenceTemplateClone(source store.InferenceModel, clone store.InferenceModel) (string, bool, error) {
	files, err := a.inferenceTemplateFiles(source, clone.ModelID)
	if err != nil {
		return "", false, err
	}
	if len(files) == 0 {
		return "", false, nil
	}
	if a.d.CatalogPackages == nil {
		return "", false, errors.New("catalog package storage is required to clone template documentation or assets")
	}
	model, err := inferencecatalog.FromFlatStoreModel(clone)
	if err != nil {
		return "", false, err
	}
	catalog := inferencecatalog.FlatCatalog{Models: []inferencecatalog.InferenceModel{model}}
	return a.persistTemplatePackage(catalog, files, "cloned")
}

// inferenceTemplateFiles collects the selected specs' assets from their own
// packages and the model's documentation from its canonical package. A clone
// writes these under its new model ID, an export under the original ID.
func (a *apiHandlers) inferenceTemplateFiles(source store.InferenceModel, modelID string) (map[string][]byte, error) {
	files := map[string][]byte{}
	for _, file := range []string{source.ReadmeZHCN, source.ReadmeEN} {
		if strings.TrimSpace(file) == "" {
			continue
		}
		data, err := a.readTemplateDocumentation(source, file)
		if err != nil {
			return nil, err
		}
		files[path.Join("models", modelID, file)] = data
	}
	for _, spec := range source.Specs {
		var assets []inferencecatalog.Asset
		if strings.TrimSpace(spec.Assets) != "" {
			if err := json.Unmarshal([]byte(spec.Assets), &assets); err != nil {
				return nil, fmt.Errorf("decode source template %s/%s assets: %w", source.ModelID, spec.Name, err)
			}
		}
		for _, asset := range assets {
			data, err := a.readInferenceTemplateSpecAsset(source, spec, asset.File)
			if err != nil {
				return nil, err
			}
			name := path.Join("models", modelID, asset.File)
			if existing, ok := files[name]; ok && !bytes.Equal(existing, data) {
				return nil, fmt.Errorf("catalog sources for %s use different content at %s; give each user spec a unique asset path", source.ModelID, asset.File)
			}
			files[name] = data
		}
	}
	return files, nil
}

func (a *apiHandlers) readInferenceTemplateSpecAsset(source store.InferenceModel, spec store.InferenceSpecRow, file string) ([]byte, error) {
	packageDigest := strings.TrimSpace(spec.PackageDigest)
	if packageDigest == "" {
		packageDigest = strings.TrimSpace(source.PackageDigest)
	}
	if a.d.CatalogPackages == nil || packageDigest == "" {
		return nil, errors.New("catalog package storage is unavailable")
	}
	data, err := a.d.CatalogPackages.ReadAsset(packageDigest, source.ModelID, file)
	if err != nil {
		return nil, fmt.Errorf("read source template %s %s asset %s: %w", source.ModelID, spec.Source, file, err)
	}
	if data == nil {
		return nil, fs.ErrNotExist
	}
	return data, nil
}

func catalogRequiresLocalFiles(catalog inferencecatalog.FlatCatalog) bool {
	for _, model := range catalog.Models {
		if model.ReadmeZHCN != "" || model.ReadmeEN != "" {
			return true
		}
		for _, spec := range model.Specs {
			if len(spec.Assets) > 0 {
				return true
			}
		}
	}
	return false
}

// materializeEditedInferenceCatalogPackage makes YAML editing lossless for
// existing packaged user specs. YAML may change structured facts, but every
// referenced file must already exist in that exact user spec's current
// content-addressed package and is revalidated against the edited SHA fields.
func (a *apiHandlers) materializeEditedInferenceCatalogPackage(catalog inferencecatalog.FlatCatalog) (string, bool, error) {
	if a.d.CatalogPackages == nil {
		return "", false, errors.New("catalog package storage is required to edit template documentation or assets")
	}
	packageCatalog := inferencecatalog.FlatCatalog{Models: make([]inferencecatalog.InferenceModel, 0, len(catalog.Models))}
	files := map[string][]byte{}
	for _, incoming := range catalog.Models {
		existing, err := a.d.Store.InferenceModelByModelID(incoming.ModelID)
		if err != nil {
			return "", false, fmt.Errorf("model %s has local files but no existing packaged template: %w", incoming.ModelID, err)
		}
		incomingNames := make(map[string]struct{}, len(incoming.Specs))
		for _, spec := range incoming.Specs {
			incomingNames[strings.TrimSpace(spec.Name)] = struct{}{}
		}
		existingUserSpecs := make(map[string]store.InferenceSpecRow)
		userProjection := *existing
		userProjection.Source = "user"
		userProjection.Specs = nil
		for _, spec := range existing.Specs {
			if spec.Source != "user" {
				continue
			}
			existingUserSpecs[spec.Name] = spec
			if _, replaced := incomingNames[spec.Name]; !replaced {
				userProjection.Specs = append(userProjection.Specs, spec)
			}
		}
		projected, err := inferencecatalog.FromFlatStoreModel(userProjection)
		if err != nil {
			return "", false, err
		}
		incoming.Source = "user"
		incoming.Specs = append(projected.Specs, incoming.Specs...)
		if existing.Source == "upstream" {
			// Canonical model metadata and documentation remain owned by the
			// embedded package. This package contains only its user specs.
			incoming.ReadmeZHCN = ""
			incoming.ReadmeEN = ""
		}
		packageCatalog.Models = append(packageCatalog.Models, incoming)

		for _, file := range []string{incoming.ReadmeZHCN, incoming.ReadmeEN} {
			if file == "" {
				continue
			}
			data, err := a.readTemplateDocumentation(*existing, file)
			if err != nil {
				return "", false, err
			}
			files[path.Join("models", incoming.ModelID, file)] = data
		}
		for _, spec := range incoming.Specs {
			stored, ok := existingUserSpecs[spec.Name]
			for _, asset := range spec.Assets {
				name := path.Join("models", incoming.ModelID, asset.File)
				if !ok {
					return "", false, fmt.Errorf("model %s spec %s asset %s is not present in an existing user package; import a .gpuworks-catalog.tar.gz package", incoming.ModelID, spec.Name, asset.File)
				}
				data, err := a.readInferenceTemplateSpecAsset(*existing, stored, asset.File)
				if err != nil {
					return "", false, err
				}
				if previous, copied := files[name]; copied && !bytes.Equal(previous, data) {
					return "", false, fmt.Errorf("model %s user specs use different content at %s; give each spec a unique asset path", incoming.ModelID, asset.File)
				}
				files[name] = data
			}
		}
	}
	return a.persistTemplatePackage(packageCatalog, files, "edited")
}

// Both edits and clones must carry the referenced models and validate every
// file before the caller can commit the new package digest to the library.
func (a *apiHandlers) persistTemplatePackage(catalog inferencecatalog.FlatCatalog, files map[string][]byte, operation string) (string, bool, error) {
	packageCatalog, err := a.withComponentModels(catalog)
	if err != nil {
		return "", false, err
	}
	packageFS, err := inferencecatalog.BuildPackageFS(time.Now().UTC().Format(time.RFC3339), packageCatalog, files)
	if err != nil {
		return "", false, fmt.Errorf("assemble %s inference catalog package: %w", operation, err)
	}
	digest, created, err := a.d.CatalogPackages.Put(packageFS)
	if err != nil {
		return "", false, fmt.Errorf("persist %s inference catalog package: %w", operation, err)
	}
	return digest, created, nil
}

// Documentation belongs to the canonical model package. Assets may instead
// belong to an individual spec and use readInferenceTemplateSpecAsset.
func (a *apiHandlers) readTemplateDocumentation(source store.InferenceModel, file string) ([]byte, error) {
	if a.d.CatalogPackages == nil || source.PackageDigest == "" {
		return nil, errors.New("catalog package storage is unavailable")
	}
	data, err := a.d.CatalogPackages.ReadDocumentation(source.PackageDigest, source.ModelID, file)
	if err != nil {
		return nil, fmt.Errorf("read source template %s documentation %s: %w", source.ModelID, file, err)
	}
	if data == nil {
		return nil, fs.ErrNotExist
	}
	return data, nil
}
