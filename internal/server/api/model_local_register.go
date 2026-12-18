package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/model/modelmetadata"
	"gpuworks.ai/gpuworks/pkg/modelconfig"
)

// Registering weights that already sit on a node: browsing its filesystem,
// reading a directory as a model, and recording the path as a model the
// platform can deploy without downloading anything.

type localModelPreview struct {
	NodeUUID        string                   `json:"node_uuid"`
	Path            string                   `json:"path"`
	SourceID        string                   `json:"source_id"`
	Name            string                   `json:"name"`
	Arch            string                   `json:"arch,omitempty"`
	Precision       string                   `json:"precision,omitempty"`
	ContextLength   int64                    `json:"context_length,omitempty"`
	WeightBytes     int64                    `json:"weight_bytes"`
	Operations      []inferenceapi.Operation `json:"operations"`
	InputModalities []string                 `json:"input_modalities,omitempty"`
	ConfigRaw       string                   `json:"config_raw,omitempty"`
	README          string                   `json:"readme,omitempty"`
	READMETruncated bool                     `json:"readme_truncated,omitempty"`
	// SourceIDHint is set when SourceID fell back to the directory name and
	// one catalog repository has that name (LOCAL_MODEL_ID_FROM_DIRECTORY_NAME).
	SourceIDHint *dto.ProductMessage `json:"source_id_hint,omitempty"`
}

func (a *apiHandlers) previewLocalModel(w http.ResponseWriter, r *http.Request) {
	if a.d.CallNode == nil {
		writeUnavailable(w, ErrorNodeRPCUnavailable, "node RPC is not configured", nil)
		return
	}
	var req struct {
		NodeUUID string `json:"node_uuid"`
		Path     string `json:"path"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	preview, _, err := a.buildLocalModelPreview(r.Context(), req.NodeUUID, req.Path, admitStrict)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

// buildLocalModelPreview inspects and admits a node directory in mode, and
// describes the model it holds. It also returns the findings a forced
// admission went past.
func (a *apiHandlers) buildLocalModelPreview(ctx context.Context, nodeUUID, path string, mode admissionMode) (localModelPreview, []dto.ModelDirFinding, error) {
	path = strings.TrimSpace(path)
	if nodeUUID == "" || path == "" {
		return localModelPreview{}, nil, productError(ErrorLocalModelFieldsRequired, "node_uuid and path are required", nil)
	}
	node, err := a.d.Store.NodeByUUID(nodeUUID)
	if err != nil {
		return localModelPreview{}, nil, err
	}
	inspection, err := a.inspectModelDir(ctx, nodeUUID, path, 0)
	if err != nil {
		return localModelPreview{}, nil, err
	}
	findings, err := a.admitInspectedDir(nodeUUID, inspection, mode)
	if err != nil {
		return localModelPreview{}, nil, err
	}
	dir := modelDirFromReport(inspection.Report)
	sourceID, name, hint, err := a.localModelIdentity(node.ID, inspection.Path)
	if err != nil {
		return localModelPreview{}, nil, err
	}
	return localModelPreview{NodeUUID: nodeUUID, Path: inspection.Path, SourceID: sourceID, Name: name, SourceIDHint: hint, Arch: archOfConfig(dir.config), Precision: modelmeta.Precision(dir.config, dir.configRaw), ContextLength: modelmeta.ContextLength(dir.config, dir.configRaw), WeightBytes: inspection.SizeBytes, Operations: inferenceapi.OperationsForTasks(dir.tasks), InputModalities: inferredModelModalities(dir.config), ConfigRaw: dir.configRaw, README: dir.readme, READMETruncated: dir.readmeTruncated}, findings, nil
}

// localModelIdentity is the model ID and name a node's directory registers
// under. A directory already registered as a local model is registered again
// to refresh its metadata, so it keeps that model's ID and name, whatever the
// rules would derive now (a directory registered before them has its
// directory name); otherwise the rules decide (localDirectoryIdentity).
func (a *apiHandlers) localModelIdentity(nodeID uint, path string) (sourceID, name string, hint *dto.ProductMessage, err error) {
	existing, err := a.d.Store.LocalModelAtNodePath(nodeID, path)
	switch {
	case err == nil:
		return existing.SourceID, existing.Name, nil, nil
	case !errors.Is(err, store.ErrNotFound):
		return "", "", nil, err
	}
	identity, hint, err := a.localDirectoryIdentity(path)
	if err != nil {
		return "", "", nil, err
	}
	return identity.SourceID, identity.SourceID, hint, nil
}

// localDirectoryIdentity is the model ID a directory registers under, checked
// against the catalog (inferencecatalog.LocalDirectoryIdentity), and the hint
// that goes with an ID taken from the directory name alone.
func (a *apiHandlers) localDirectoryIdentity(path string) (inferencecatalog.LocalIdentity, *dto.ProductMessage, error) {
	modelIDs, err := a.d.Store.InferenceModelIDs()
	if err != nil {
		return inferencecatalog.LocalIdentity{}, nil, err
	}
	specs, err := a.d.Store.ListInferenceSpecWeightSources()
	if err != nil {
		return inferencecatalog.LocalIdentity{}, nil, err
	}
	identity := inferencecatalog.LocalDirectoryIdentity(path, inferencecatalog.KnownRepos(modelIDs, specs))
	if identity.Suggestion == "" {
		return identity, nil, nil
	}
	return identity, &dto.ProductMessage{
		Code:    messages.ErrorLocalModelIDFromDirectoryName,
		Params:  map[string]any{"directory": identity.SourceID, "repo": identity.Suggestion},
		Message: fmt.Sprintf("The model ID is the directory name %s, which no template recognizes. The template library has %s; if this directory holds that model, change the model ID to it so deployments can recommend its templates.", identity.SourceID, identity.Suggestion),
	}, nil
}

// modelDir is what a model directory on a node says about the model: its
// config.json, parsed and raw, and its README. A directory without config.json
// is still a model - what it must contain is the engine's business, not the
// platform's (a GGUF-only repository has none) - it just states no metadata,
// so config is nil and configRaw empty.
type modelDir struct {
	config          *modelconfig.Config
	configRaw       string
	readme          string
	readmeTruncated bool
	tasks           []string
}

// modelDirFromReport is what a node's report of a directory says about the
// model in it.
func modelDirFromReport(report modelmetadata.Report) modelDir {
	out := modelDir{configRaw: report.ConfigRaw, readme: report.README, tasks: report.Tasks}
	if report.ConfigRaw != "" {
		out.config, _ = modelconfig.Parse(strings.NewReader(report.ConfigRaw))
	}
	return out
}

// model is the model row a directory describes, under the identity given.
func (d modelDir) model(source, sourceID, revision, name string, weightBytes int64) *store.Model {
	operations, _ := json.Marshal(inferenceapi.OperationsForTasks(d.tasks))
	modalities, _ := json.Marshal(inferredModelModalities(d.config))
	precision := modelmeta.Precision(d.config, d.configRaw)
	return &store.Model{
		Source: source, SourceID: sourceID, Revision: revision, Name: name, Arch: archOfConfig(d.config),
		WeightBytes: weightBytes, Dtype: precision, Meta: d.configRaw, Operations: string(operations),
		InputModalities: string(modalities), README: d.readme, ContextLength: modelmeta.ContextLength(d.config, d.configRaw),
		Precision: precision,
	}
}

func archOfConfig(cfg *modelconfig.Config) string {
	if cfg == nil {
		return ""
	}
	if len(cfg.Architectures) > 0 {
		return cfg.Architectures[0]
	}
	return cfg.ModelType
}

func (a *apiHandlers) registerLocalModel(w http.ResponseWriter, r *http.Request) {
	if a.d.CallNode == nil {
		writeUnavailable(w, ErrorNodeRPCUnavailable, "node RPC is not configured", nil)
		return
	}
	var req struct {
		NodeUUID  string `json:"node_uuid"`
		Path      string `json:"path"`
		SourceID  string `json:"source_id"`
		Name      string `json:"name"`
		StorageID uint   `json:"storage_id"`

		Force bool `json:"force,omitempty"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if !validateName(w, req.Name) {
		return
	}
	preview, findings, err := a.buildLocalModelPreview(r.Context(), req.NodeUUID, req.Path, admissionModeFor(req.Force))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(req.SourceID) != "" {
		preview.SourceID = strings.TrimSpace(req.SourceID)
	}
	if strings.TrimSpace(req.Name) != "" {
		preview.Name = strings.TrimSpace(req.Name)
	}
	if !validateName(w, preview.Name) {
		return
	}
	operationsJSON, _ := json.Marshal(preview.Operations)
	modalitiesJSON, _ := json.Marshal(preview.InputModalities)
	// The preview is what the person confirmed, so the row is built from it
	// rather than read again.
	entity := &store.Model{Source: "local", SourceID: preview.SourceID, Revision: "local", Name: preview.Name, Arch: preview.Arch, WeightBytes: preview.WeightBytes, Dtype: preview.Precision, Meta: preview.ConfigRaw, Operations: string(operationsJSON), InputModalities: string(modalitiesJSON), README: preview.README, ContextLength: preview.ContextLength, Precision: preview.Precision}
	node, err := a.d.Store.NodeByUUID(req.NodeUUID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	storage, err := a.localStorageForNode(0, node, req.StorageID)
	if err != nil || storage.Type != proto.StorageLocal {
		writeProductError(w, http.StatusBadRequest, ErrorStorageTypeInvalid, "a node's directory is registered into a local storage", nil)
		return
	}
	// Metadata read past findings never replaces what an earlier
	// registration committed about the model.
	register := a.d.Store.RegisterLocalModel
	if len(findings) > 0 {
		register = a.d.Store.RegisterLocalModelKeepingMetadata
	}
	m, _, err := register(entity, store.FileRef{StorageID: storage.ID, NodeID: node.ID}, preview.Path, preview.WeightBytes)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, dto.RegisteredModel{Model: a.modelDTO(m, true), RegistrationFindings: findings})
}

func (a *apiHandlers) registerModelPath(w http.ResponseWriter, r *http.Request) {
	if a.d.CallNode == nil {
		writeUnavailable(w, ErrorNodeRPCUnavailable, "node RPC is not configured", nil)
		return
	}
	id := parseUint(chi.URLParam(r, "id"))
	var req struct {
		NodeUUID  string `json:"node_uuid"`
		Path      string `json:"path"`
		StorageID uint   `json:"storage_id"`

		Force bool `json:"force,omitempty"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	req.Path = strings.TrimSpace(req.Path)
	if req.Path == "" {
		writeProductError(w, http.StatusBadRequest, ErrorModelPathRequired, "path is required", nil)
		return
	}
	m, err := a.d.Store.GetModel(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	node, err := a.d.Store.NodeByUUID(req.NodeUUID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	// A model registered while the management node could not read its
	// source has no metadata yet: the directory being registered can fill it
	// in the same call. Always inspect it to validate the selected directory,
	// even when the model already has metadata.
	inspection, err := a.inspectModelDir(r.Context(), node.UUID, req.Path, 0)
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	findings, err := a.admitInspectedDir(node.UUID, inspection, admissionModeFor(req.Force))
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	storage, err := a.localStorageForNode(m.ID, node, req.StorageID)
	if err != nil || storage.Type != proto.StorageLocal {
		writeProductError(w, http.StatusBadRequest, ErrorStorageTypeInvalid, "a node's directory is registered into a local storage", nil)
		return
	}
	if _, err := a.d.Store.RegisterModelFile(store.FileRef{ModelID: m.ID, StorageID: storage.ID, NodeID: node.ID}, inspection.Path, inspection.SizeBytes); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if err := a.completeFromLocalCopy(m, inspection); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, dto.ModelPathRegistered{Status: "registered", RegistrationFindings: findings})
}

// fsListResponse is the agent's fs.list answer (proto.RPCFSList).
type fsListResponse struct {
	Path    string    `json:"path"`
	Entries []fsEntry `json:"entries"`
}

// fsListing is GET /nodes/{uuid}/fs: one directory and its entries.
type fsListing struct {
	Path  string    `json:"path"`
	Items []fsEntry `json:"items"`
	Total int       `json:"total"`
}

type fsEntry struct {
	Name  string `json:"name"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
}

func callNodeFSList(ctx context.Context, call func(context.Context, string, string, any) (json.RawMessage, error), nodeUUID, path string) (fsListResponse, error) {
	raw, err := call(ctx, nodeUUID, proto.RPCFSList, map[string]string{"path": path})
	if err != nil {
		return fsListResponse{}, err
	}
	var out fsListResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return fsListResponse{}, err
	}
	return out, nil
}
