package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/hardwarecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// listInferenceTemplates answers GET /inference-templates: always one page
// (page and page_size as on every paged list, page 1 of 50 by default) of the
// templates the hardware and text filters match.
func (a *apiHandlers) listInferenceTemplates(w http.ResponseWriter, r *http.Request) {
	query, err := parseListQuery(r, nil)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	models, err := a.inTenant(r).VisibleInferenceModels(a.deploymentCaller(r).Account)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	models = templatesWithWeight(models, r.URL.Query().Get("weight_provider"), r.URL.Query().Get("weight_repo"), r.URL.Query().Get("weight_revision"))
	filtered, err := filterInferenceModels(models, r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	page, states, err := a.inferenceTemplatePage(filtered, query)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	canExport := canRequest(r, auth.ActionTemplatesManage)
	for i := range page.Items {
		page.Items[i].CanExport = canExport
	}
	etag := inferenceTemplateETag(filtered, r.URL.RawQuery+strconv.FormatBool(canExport), states)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", etag)
	writeJSON(w, http.StatusOK, page)
}

func (a *apiHandlers) listInferenceTemplateIndex(w http.ResponseWriter, r *http.Request) {
	// Scoping the compatibility to one node reads that node, so node_uuid
	// takes nodes.read as well (ADR 0101 decision 4). A caller outside the
	// default tenant never has it (the nodes are the platform's), so the
	// answer cannot tell it whether a node uuid exists or is online,
	// and it is asked before anything else in the request is judged.
	if strings.TrimSpace(r.URL.Query().Get("node_uuid")) != "" && !a.requireAction(w, r, auth.ActionNodesRead) {
		return
	}
	tenant, account := a.inTenant(r), a.deploymentCaller(r).Account
	var models []store.InferenceModel
	var modelKey string
	var err error
	if query := r.URL.Query(); query.Has("related_to") {
		key := strings.TrimSpace(query.Get("related_to"))
		if len(query["related_to"]) != 1 || inferencecatalog.ValidateModelID(key) != nil {
			writeErr(w, http.StatusBadRequest, listFilterError("related_to", key))
			return
		}
		modelKey, models, err = tenant.RelatedInferenceModels(account, key)
	} else {
		models, err = tenant.VisibleInferenceModels(account)
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	models, err = filterInferenceModels(models, r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	hardware, projectCompatibility, status, err := a.templateCompatibilityGPUs(r)
	if err != nil {
		writeErr(w, status, err)
		return
	}
	if modelKey != "" && !projectCompatibility && canRequest(r, auth.ActionNodesRead) {
		hardware, err = (deployment.CommunityInventory{Store: a.d.Store}).CatalogGPUs(r.Context())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		projectCompatibility = len(hardware) > 0
	}
	items := make([]dto.InferenceTemplateIndexItem, 0, len(models))
	for _, model := range models {
		compatible := map[string]bool{}
		if projectCompatibility {
			compatible, err = compatibleTemplateProfiles(model, hardware)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, err)
				return
			}
		}
		engines, scenarios := map[string]struct{}{}, map[string]struct{}{}
		profiles := make([]dto.InferenceProfileSummary, 0, len(model.Specs))
		for _, spec := range model.Specs {
			engines[spec.Engine] = struct{}{}
			if spec.Scenario != "" {
				scenarios[spec.Scenario] = struct{}{}
			}
			var gpus dto.GPUPredicate
			_ = json.Unmarshal([]byte(spec.GPUs), &gpus)
			sources, _ := inferencecatalog.DecodeWeightSources(spec.WeightSources)
			repoIDs := make([]string, 0, len(sources))
			seenRepoIDs := make(map[string]struct{}, len(sources))
			for _, source := range sources {
				repoID := strings.TrimSpace(source.RepoID)
				key := strings.ToLower(repoID)
				if repoID == "" || key == "" {
					continue
				}
				if _, exists := seenRepoIDs[key]; exists {
					continue
				}
				seenRepoIDs[key] = struct{}{}
				repoIDs = append(repoIDs, repoID)
			}
			var detectedCompatible *bool
			if projectCompatibility {
				value := compatible[spec.Source+"\x00"+spec.Name]
				detectedCompatible = &value
			}
			profiles = append(profiles, dto.InferenceProfileSummary{
				DetectedCompatible: detectedCompatible,
				Source:             spec.Source, Name: spec.Name, DisplayNameZHCN: spec.DisplayNameZHCN, DisplayNameEN: spec.DisplayNameEN, Scenario: spec.Scenario,
				Engine: spec.Engine, Image: spec.Image, Quantization: spec.Quantization, WeightBytes: spec.WeightBytes,
				WeightRepoIDs: repoIDs, GPUs: gpus,
			})
			if modelKey != "" {
				profile := &profiles[len(profiles)-1]
				if limit := inferencecatalog.ContextLimit(spec.Args); limit != "" {
					if n, err := strconv.ParseInt(limit, 10, 64); err == nil && n > 0 {
						profile.ContextLength = n
					}
				} else if spec.Source != store.CommunitySpecSource {
					profile.ContextLength = model.ContextLength
				}
				for _, source := range sources {
					profile.WeightSources = append(profile.WeightSources, dto.WeightSource(source))
				}
			}
		}
		items = append(items, dto.InferenceTemplateIndexItem{ID: model.ID, ModelID: model.ModelID, DisplayTitle: model.DisplayTitle, Source: model.Source, Engines: sortedKeys(engines), Scenarios: sortedKeys(scenarios), Profiles: profiles})
	}
	answer := dto.InferenceTemplateIndex{Items: items, ModelKey: modelKey}
	if projectCompatibility && modelKey == "" {
		answer.Hardware = []dto.DetectedTemplateChip{}
		for _, gpu := range hardware {
			answer.Hardware = append(answer.Hardware, detectedTemplateChipDTO(gpu.Vendor, gpu.Name, hardwarecatalog.FormatCC(gpu.CC), gpu.ArchID))
		}
	}
	writeJSON(w, http.StatusOK, answer)
}

func (a *apiHandlers) listInferenceTemplateOrganizations(w http.ResponseWriter, r *http.Request) {
	models, err := a.inTenant(r).VisibleInferenceModels(a.deploymentCaller(r).Account)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	models, err = filterInferenceModels(models, r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	counts := map[string]int64{}
	for _, model := range models {
		organization := model.ModelID
		if slash := strings.IndexByte(organization, '/'); slash >= 0 {
			organization = organization[:slash]
		}
		counts[organization]++
	}
	keys := make([]string, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	items := make([]dto.InferenceTemplateOrganization, 0, len(keys))
	for _, key := range keys {
		items = append(items, dto.InferenceTemplateOrganization{Organization: key, Models: counts[key]})
	}
	writeJSON(w, http.StatusOK, dto.InferenceTemplateOrganizations{Items: items})
}

func (a *apiHandlers) getInferenceTemplate(w http.ResponseWriter, r *http.Request) {
	modelID := strings.Trim(strings.TrimSpace(chi.URLParam(r, "*")), "/")
	model, err := a.inTenant(r).VisibleInferenceModel(a.deploymentCaller(r).Account, modelID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	manage := canRequest(r, auth.ActionTemplatesManage)
	view := dto.InferenceTemplateDetail{
		InferenceTemplate: inferenceTemplateView(*model),
		CanDelete:         model.Source == "user" && manage,
	}
	for _, spec := range model.Specs {
		if spec.Source != "user" {
			view.CanDelete = false
		} else if manage && len(model.Specs) > 1 {
			view.CanDeleteSpec = true
		}
	}
	detected, err := a.d.Store.ListDistinctDetectedGPUs()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	gpus := make([]chipmatch.GPU, 0, len(detected))
	for _, gpu := range detected {
		gpus = append(gpus, chipmatch.ReportedGPU(gpu.Name, gpu.Vendor, gpu.ArchID, gpu.CC))
	}
	support, err := detectedTemplateSupport(*model, gpus)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	view.DetectedSupport = &support
	view.CanExport = canRequest(r, auth.ActionTemplatesManage)
	view.ExportSingleOnly = duplicateSpecNames(model.Specs)
	view.ReadmeZHCNContent = a.readInferenceTemplateDocumentation(*model, model.ReadmeZHCN)
	view.ReadmeENContent = a.readInferenceTemplateDocumentation(*model, model.ReadmeEN)
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, view)
}

func (a *apiHandlers) summarizeInferenceTemplates(w http.ResponseWriter, r *http.Request) {
	models, err := a.inTenant(r).VisibleInferenceModels(a.deploymentCaller(r).Account)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	models, err = filterInferenceModels(models, r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var specs int64
	for _, model := range models {
		specs += int64(len(model.Specs))
	}
	writeJSON(w, http.StatusOK, dto.InferenceTemplateSummary{Deployable: specs, Models: int64(len(models))})
}

func (a *apiHandlers) listTemplateChips(w http.ResponseWriter, _ *http.Request) {
	rows := hardwarecatalog.List()
	items := make([]dto.TemplateChip, 0, len(rows))
	for _, row := range rows {
		items = append(items, templateChipDTO(row))
	}
	writeJSON(w, http.StatusOK, dto.NewList(items))
}

func (a *apiHandlers) listDetectedTemplateChips(w http.ResponseWriter, _ *http.Request) {
	rows, err := a.d.Store.ListDistinctDetectedGPUs()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	items := make([]dto.DetectedTemplateChip, 0, len(rows))
	for _, row := range rows {
		items = append(items, detectedTemplateChipDTO(row.Vendor, row.Name, row.CC, row.ArchID))
	}
	writeJSON(w, http.StatusOK, dto.NewList(items))
}

func (a *apiHandlers) importInferenceTemplates(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if r.URL.Query().Has("from_deployment") {
		a.saveDeploymentCopy(w, r, raw)
		return
	}
	overwrite, _ := strconv.ParseBool(r.URL.Query().Get("overwrite"))
	catalog, files, err := a.decodeInferenceCatalog(raw)
	if errors.Is(err, inferencecatalog.ErrMarketEnvelope) {
		a.requireCommunityPreview(w, r, raw)
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, catalogInvalid(err))
		return
	}
	if files == nil {
		// This may contact a remote registry. The write below revalidates
		// component references against the current catalog under the lock.
		a.backfillInferenceCatalogWeightBytes(r, &catalog)
	}
	needsFiles := files == nil && catalogRequiresLocalFiles(catalog)
	if needsFiles && !overwrite {
		writeProductError(w, http.StatusBadRequest, ErrorCatalogPackageRequiredForFiles, "catalog assets and documentation require a .gpuworks-catalog.tar.gz package, or overwrite of an existing packaged model", nil)
		return
	}
	var result dto.InferenceTemplateImportResult
	err = a.updateCatalog(func(change *catalogChange) error {
		if files != nil {
			if err := change.put(files); err != nil {
				return catalogInvalid(err)
			}
		} else if needsFiles {
			for _, m := range catalog.Models {
				if _, err := a.inTenant(r).VisibleInferenceModel(a.deploymentCaller(r).Account, m.ModelID); err != nil {
					if errors.Is(err, store.ErrNotFound) {
						// A file-backed edit needs a visible base package. Respond
						// identically for a missing model and another owner's model.
						return catalogInvalid(errors.New("model " + m.ModelID + " has local files but no existing packaged template"))
					}
					return err
				}
			}
			var err error
			change.digest, change.created, err = a.materializeEditedInferenceCatalogPackage(catalog)
			if err != nil {
				return err
			}
			stored, err := a.d.CatalogPackages.Load(change.digest)
			if err != nil {
				return err
			}
			// The package includes dependencies. Write only the edited models.
			catalog = modelsNamedIn(stored.Catalog, catalog)
		}
		models, err := a.importedStoreModels(catalog)
		if err != nil {
			return catalogInvalid(err)
		}
		change.attach(models)
		result.Models, result.PackageDigest = len(models), change.digest
		return a.inTenant(r).ImportUserCatalog(a.deploymentCaller(r).Account, models, overwrite)
	})
	if err != nil {
		if errors.Is(err, store.ErrCommunityReadOnly) {
			writeErr(w, http.StatusConflict, refusalManaged())
			return
		}
		writeErr(w, catalogImportErrorStatus(err), err)
		return
	}
	result.Warnings = catalogWarningIssues(catalog)
	writeJSON(w, http.StatusOK, result)
}

func catalogImportErrorStatus(err error) int {
	if errors.Is(err, store.ErrNotFound) {
		return http.StatusNotFound
	}
	if errors.Is(err, store.ErrInferenceCatalogConflict) || errors.Is(err, store.ErrCommunityReadOnly) {
		return http.StatusConflict
	}
	return http.StatusBadRequest
}

func (a *apiHandlers) decodeInferenceCatalog(raw []byte) (inferencecatalog.FlatCatalog, fs.FS, error) {
	if len(raw) >= 2 && raw[0] == 0x1f && raw[1] == 0x8b {
		if a.d.CatalogPackages == nil {
			return inferencecatalog.FlatCatalog{}, nil, errors.New("catalog package storage is unavailable")
		}
		archive, err := inferencecatalog.ReadImportArchive(bytes.NewReader(raw))
		if err != nil {
			return inferencecatalog.FlatCatalog{}, nil, err
		}
		return archive.Package.Catalog, archive.FS, nil
	}
	if inferencecatalog.HasMarketEnvelope(raw) {
		return inferencecatalog.FlatCatalog{}, nil, inferencecatalog.ErrMarketEnvelope
	}
	catalog, err := inferencecatalog.DecodeYAML(raw)
	if err != nil {
		return inferencecatalog.FlatCatalog{}, nil, err
	}
	err = a.validateWithComponentModels(&catalog)
	return catalog, nil, err
}

// Each catalog write publishes at most one immutable package.
type catalogChange struct {
	packages *packages.Store
	digest   string
	created  bool
}

// updateCatalog serializes package publication, the database change and
// cleanup. Do remote I/O before entering and write the HTTP response after.
// apply must report the outcome of the write, not a later readback.
func (a *apiHandlers) updateCatalog(apply func(*catalogChange) error) error {
	a.catalogWrite.Lock()
	defer a.catalogWrite.Unlock()
	change := catalogChange{packages: a.d.CatalogPackages}
	if err := apply(&change); err != nil {
		a.removeCatalogPackageOnFailure(change.digest, change.created)
		return err
	}
	a.pruneUnreferencedCatalogPackages()
	a.pruneCommunityFiles()
	return nil
}

func (c *catalogChange) put(files fs.FS) error {
	var err error
	c.digest, c.created, err = c.packages.Put(files)
	return err
}

func (c *catalogChange) attach(models []store.InferenceModel) {
	for i := range models {
		models[i].PackageDigest = c.digest
		for j := range models[i].Specs {
			models[i].Specs[j].PackageDigest = c.digest
		}
	}
}

func (a *apiHandlers) removeCatalogPackageOnFailure(digest string, created bool) {
	if created && digest != "" && a.d.CatalogPackages != nil {
		// A concurrent request may have committed the same immutable digest after
		// this request created it but before this request's DB transaction failed.
		// Prefer a harmless orphan over deleting a package another deployment now
		// references; the normal GC will remove it once it is truly unreachable.
		referenced, err := a.d.Store.ReferencedCatalogPackageDigests()
		if err != nil {
			return
		}
		for _, reference := range referenced {
			if reference == digest {
				return
			}
		}
		_ = a.d.CatalogPackages.Remove(digest)
	}
}

// User YAML deliberately permits an omitted weight_bytes. The production
// metadata fetcher resolves the first reachable source, with the configured
// source preferred, and leaves the value unknown when every source fails.
func (a *apiHandlers) backfillInferenceCatalogWeightBytes(r *http.Request, catalog *inferencecatalog.FlatCatalog) {
	if catalog == nil || a.d.FetchModelMeta == nil {
		return
	}
	for modelIndex := range catalog.Models {
		for specIndex := range catalog.Models[modelIndex].Specs {
			spec := &catalog.Models[modelIndex].Specs[specIndex]
			if spec.WeightBytes > 0 {
				continue
			}
			sources := append([]inferencecatalog.WeightSource(nil), spec.Weights.Sources...)
			for _, source := range sources {
				// A rank-scoped spec states one rank's size: rank 0's subfolder.
				subfolder := deploy.ExpandRankSubfolder(source.Subfolder, 0)
				meta, err := a.storeDeployments().FetchModelMeta(r.Context(), source.Provider, source.RepoID, source.Revision, subfolder, "")
				if err == nil && meta != nil && meta.WeightBytes > 0 {
					spec.WeightBytes = meta.WeightBytes
					break
				}
			}
		}
	}
}

func inferenceTemplateView(model store.InferenceModel) dto.InferenceTemplate {
	out := dto.InferenceTemplate{ID: model.ID, ModelID: model.ModelID, DisplayTitle: model.DisplayTitle, ParameterCount: model.ParameterCount, Architecture: model.Architecture, ReadmeZHCN: model.ReadmeZHCN, ReadmeEN: model.ReadmeEN, ContextLength: model.ContextLength, ReleaseDate: model.ReleaseDate, Source: model.Source, Specs: []dto.InferenceSpecDTO{}}
	_ = json.Unmarshal([]byte(model.InputModalities), &out.InputModalities)
	_ = json.Unmarshal([]byte(model.Unsupported), &out.Unsupported)
	for _, spec := range model.Specs {
		view := dto.InferenceSpecDTO{ID: spec.ID, Source: spec.Source, Name: spec.Name, DisplayNameZHCN: spec.DisplayNameZHCN, DisplayNameEN: spec.DisplayNameEN, Scenario: spec.Scenario, Engine: spec.Engine, Image: spec.Image, Quantization: spec.Quantization, WeightBytes: spec.WeightBytes, RuntimeWeightBytes: spec.RuntimeWeightBytes, ShmBytes: spec.ShmBytes, MemlockUnlimited: spec.MemlockUnlimited, StartTimeoutSec: spec.StartTimeoutSec, CPULimitMillis: spec.CPULimitMillis, MemoryLimitBytes: spec.MemoryLimitBytes, PreStartScript: spec.PreStartScript, PDMode: pdmode.CanonicalName(spec.PDMode), ManualCommand: spec.ManualCommand}
		view.PDRoles = pdRoleShapesView(spec.PDRoles)
		view.CatalogChannel, view.CatalogVersion = spec.CatalogChannel, spec.CatalogVersion
		if policy := spec.PDPolicy; policy != nil {
			view.PDPolicy = &dto.InferencePDPolicy{Fallback: policy.Fallback, KVLoadFailure: policy.KVLoadFailure}
		}
		if layout := spec.MultiNode.Effective(); layout != nil {
			view.MultiNode = &dto.InferenceMultiNode{Nodes: layout.Nodes, TP: layout.TP, PP: layout.PP, Replicas: layout.Replicas}
		}
		if sources, _ := inferencecatalog.DecodeWeightSources(spec.WeightSources); sources != nil {
			view.WeightSources = make([]dto.WeightSource, 0, len(sources))
			for _, source := range sources {
				view.WeightSources = append(view.WeightSources, dto.WeightSource(source))
			}
		}
		view.ImageSources, _ = inferencecatalog.DecodeImageSources(spec.ImageSources)
		_ = json.Unmarshal([]byte(spec.GPUs), &view.GPUs)
		_ = json.Unmarshal([]byte(spec.Args), &view.Args)
		_ = json.Unmarshal([]byte(spec.Env), &view.Env)
		_ = json.Unmarshal([]byte(spec.PreStartArgv), &view.PreStartArgv)
		_ = json.Unmarshal([]byte(spec.DockerArgs), &view.DockerArgs)
		_ = json.Unmarshal([]byte(spec.Assets), &view.Assets)
		_ = json.Unmarshal([]byte(spec.Entrypoint), &view.Entrypoint)
		// The image tag gives the release here; evaluate, which also reads the
		// image catalog, answers for the form once it runs.
		view.EngineDecidesParamKeys, _ = deploy.EngineDecidesParameterKeys(spec.Engine, deploy.LaunchShape{
			Entrypoint: view.Entrypoint, Args: view.Args, EngineVersion: deploy.ImageEngineVersion(spec.Engine, spec.Image, ""),
		})
		_ = json.Unmarshal([]byte(spec.Placement), &view.Placement)
		if raw, err := deployment.EffectiveTemplateAPIContract(model, spec); err == nil {
			_ = json.Unmarshal(raw, &view.API)
			enrichTemplateAPIContract(view.API, raw)
		}
		_ = json.Unmarshal([]byte(spec.Components), &view.Components)
		view.Dirs = managedDirsView(spec.Dirs)
		out.Specs = append(out.Specs, view)
	}
	return out
}

// enrichTemplateAPIContract fills in each operation's protocol facts and its
// usage example. The example is generated from the spec's whole declaration
// (raw): request defaults and a declared example input included, which the
// view itself does not carry.
func enrichTemplateAPIContract(contract *dto.APIContract, raw json.RawMessage) {
	if contract == nil {
		return
	}
	var declared inferenceapi.Contract
	_ = json.Unmarshal(raw, &declared)
	for index := range contract.Operations {
		operation := &contract.Operations[index]
		definition, ok := inferenceapi.Lookup(operation.Type)
		if !ok {
			continue
		}
		operation.RequestEncodings = definition.RequestEncodings
		operation.Renderer = definition.Renderer
		operation.Response = definition.Response
		if operation.Mode == "async" {
			operation.Async = definition.Async
		}
		source := inferenceapi.Operation{Type: operation.Type, Endpoint: operation.Endpoint, Mode: operation.Mode}
		for _, candidate := range declared.Operations {
			if candidate.Type == operation.Type {
				source = candidate
				break
			}
		}
		if example, err := inferenceapi.BuildExample(source, "<served-model>"); err == nil {
			operation.Example = &example
		}
	}
}
