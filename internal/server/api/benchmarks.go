package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/benchrun"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/messages"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
	benchmeta "gpuworks.ai/gpuworks/pkg/bench"
	"gpuworks.ai/gpuworks/pkg/bench/loadgen"
)

// benchmarkMetaDTO is the benchmark dictionary and the site's queue limit:
// how long a queued run may wait before it ends unadmitted (ADR 0124).
type benchmarkMetaDTO struct {
	benchmeta.Meta
	QueueMaxWaitS int64 `json:"queue_max_wait_s"`
}

func (a *apiHandlers) getBenchmarkMeta(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, benchmarkMetaDTO{Meta: benchmeta.Dictionary(), QueueMaxWaitS: a.d.Store.BenchmarkQueuePolicy().MaxWaitSeconds})
}

func (a *apiHandlers) getBenchmark(w http.ResponseWriter, r *http.Request) {
	run, err := a.inTenant(r).GetBenchmarkRunContext(r.Context(), parseUint(chi.URLParam(r, "id")))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, 404, err)
		return
	}
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	out, err := a.oneBenchmarkDTOContext(r.Context(), run, true)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, a.benchmarkAnswer(r, out))
}

func (a *apiHandlers) downloadBenchmarkDetail(w http.ResponseWriter, r *http.Request) {
	runID := parseUint(chi.URLParam(r, "id"))
	seq := parseUint(chi.URLParam(r, "seq"))
	points, err := a.inTenant(r).ListBenchmarkPointsContext(r.Context(), runID)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	for _, p := range points {
		if uint(p.Seq) == seq && p.DetailPath != "" {
			// The reference resolves to a name in this member's artifact
			// directory whichever member wrote it; one that does not resolve
			// is no detail (ADR 0118 decisions 13 and 14).
			root := filepath.Clean(a.d.Benchmarks.ArtifactDir)
			clean, ok := benchexec.ResolveDetail(root, p.DetailPath, runID, p.Seq)
			if root == "." || !ok {
				writeErr(w, 404, store.ErrNotFound)
				return
			}
			if fetchErr := a.ensureBenchmarkDetail(r.Context(), filepath.Base(clean), clean); fetchErr != nil {
				writeErr(w, http.StatusServiceUnavailable, fetchErr)
				return
			}
			// Only a whole gzip stream is served; a fragment an older writer
			// left is no detail at all (ADR 0118 decision 9).
			if !benchexec.DetailValid(clean, int64(benchmeta.MaxDetailCapMB)*1024*1024) {
				writeErr(w, 404, store.ErrNotFound)
				return
			}
			f, e := os.Open(clean)
			if e != nil {
				writeErr(w, 404, e)
				return
			}
			defer f.Close()
			w.Header().Set("Content-Type", "application/gzip")
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=benchmark-%d-point-%d.jsonl.gz", runID, p.Seq))
			http.ServeContent(w, r, filepath.Base(clean), time.Time{}, f)
			return
		}
	}
	writeErr(w, 404, store.ErrNotFound)
}

func (a *apiHandlers) createBenchmark(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name            string          `json:"name"`
		TargetKind      string          `json:"target_kind"`
		DeploymentID    uint            `json:"deployment_id"`
		BaseURL         string          `json:"base_url"`
		APIKey          string          `json:"api_key"`
		Model           string          `json:"model"`
		LoadOrigin      string          `json:"load_origin"`
		Dataset         json.RawMessage `json:"dataset"`
		Mode            string          `json:"mode"`
		Search          json.RawMessage `json:"search"`
		KeepDetail      bool            `json:"keep_detail"`
		DetailCapMB     int             `json:"detail_cap_mb"`
		NumGPUs         int             `json:"num_gpus"`
		TokenizerRef    string          `json:"tokenizer_ref"`
		TokenizerSource string          `json:"tokenizer_source"`
		// ConflictPolicy is what to do when the run conflicts with one not
		// yet finished: refuse (the default), queue, or start anyway.
		ConflictPolicy string `json:"conflict_policy"`
		// AllowConflict is the older spelling of conflict_policy "start".
		AllowConflict bool `json:"allow_conflict"`
		// InstanceUUID measures one instance of the deployment directly instead
		// of the deployment through the gateway (plan D9).
		InstanceUUID string `json:"instance_uuid"`
		// PriorityClass is the request priority class the run's requests ask
		// the gateway for; only a run whose requests go through it may name one.
		PriorityClass string `json:"priority_class"`
	}
	if !decodeJSONBodyAs(w, r, &req, jsonBody{Limit: benchmarkCreateBodyLimit}) {
		return
	}
	if !validateName(w, req.Name) {
		return
	}
	policy, err := benchmarkConflictPolicy(req.ConflictPolicy, req.AllowConflict)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if req.TargetKind == "" {
		req.TargetKind = "external"
	}
	if req.TargetKind != "external" && req.TargetKind != "instance" {
		writeErr(w, 400, benchmarkParameterError("target_kind", fmt.Sprintf("unknown benchmark target_kind %q", req.TargetKind)))
		return
	}
	if req.Mode == "" {
		req.Mode = "grid"
	}
	if req.NumGPUs < 0 {
		writeProductError(w, 400, ErrorBenchmarkGPUCountNegative, "num_gpus cannot be negative", nil)
		return
	}
	if len(req.Dataset) == 0 {
		req.Dataset = json.RawMessage(fmt.Sprintf(`{"kind":"random","input_tokens":%d,"output_tokens":%d}`, benchmeta.DefaultInputTokens, benchmeta.DefaultOutputTokens))
	}
	datasetConfig, err := validateBenchmarkDataset(req.Dataset)
	if err != nil {
		writeProductError(w, 400, ErrorBenchmarkAgenticInvalid, "invalid benchmark dataset config", map[string]any{"detail": err.Error()})
		return
	}
	if datasetConfig.Kind == "agenttrace" {
		writeProductError(w, 400, ErrorBenchmarkDatasetRetired, "ETO WebShop has been removed and cannot be used for new runs", map[string]any{"kind": datasetConfig.Kind})
		return
	}
	if req.DetailCapMB < 0 {
		writeErr(w, 400, benchmarkParameterError("detail_cap_mb", "detail_cap_mb cannot be negative"))
		return
	}
	if req.DetailCapMB == 0 {
		req.DetailCapMB = benchmeta.DefaultDetailCapMB
	}
	if req.DetailCapMB > benchmeta.MaxDetailCapMB {
		writeProductError(w, 400, ErrorBenchmarkDetailCapTooLarge, fmt.Sprintf("detail_cap_mb cannot exceed %d", benchmeta.MaxDetailCapMB), map[string]any{"maximum": benchmeta.MaxDetailCapMB})
		return
	}
	if len(req.Search) == 0 {
		req.Search = json.RawMessage(`{"concurrency":1}`)
	}
	if err := validateBenchmarkLoad(req.Mode, req.Search, datasetConfig); err != nil {
		writeErr(w, 400, err)
		return
	}
	req.Search = benchmarkSearchLengths(req.Search, datasetConfig)
	if req.TargetKind == "external" && strings.TrimSpace(req.Model) == "" {
		writeErr(w, 400, benchmarkParameterError("model", "external target model required"))
		return
	}
	instanceUUID := ""
	var targetDeployment *store.Deployment
	var targetModel *store.Model
	var targetInstance *store.Instance
	var targetInstances []store.Instance
	var targetNode *store.Node
	entry := ""
	if req.TargetKind == "instance" {
		target, targetErr := a.resolveManagedBenchmarkTarget(r, req.DeploymentID, req.InstanceUUID, req.LoadOrigin)
		if targetErr != nil {
			targetErr.write(w)
			return
		}
		targetDeployment, targetModel, targetInstances, targetInstance, targetNode = target.deployment, target.modelRow, target.instances, target.instance, target.node
		req.BaseURL, req.Model, req.LoadOrigin, entry = target.baseURL, target.model, target.origin, target.entry
		instanceUUID = target.instanceUUID
		if target.apiKey != "" {
			req.APIKey = target.apiKey
		}
		if target.numGPUs > 0 {
			req.NumGPUs = target.numGPUs
		}
	}
	class, ok := a.benchmarkPriorityClass(w, r, req.PriorityClass, entry)
	if !ok {
		return
	}
	req.PriorityClass = class
	if req.TargetKind == "external" {
		if strings.TrimSpace(req.BaseURL) == "" {
			writeProductError(w, 400, ErrorBenchmarkExternalURLRequired, "external target url required", nil)
			return
		}
		req.BaseURL, _ = loadgen.NormalizeBaseURL(req.BaseURL)
		if err := a.probeExternalBenchmark(r.Context(), req.LoadOrigin, req.BaseURL, req.APIKey); err != nil {
			writeBenchmarkProbeError(w, fmt.Errorf("external endpoint probe failed: %w", err), req.BaseURL)
			return
		}
	}
	if req.LoadOrigin == "" {
		req.LoadOrigin = "server"
	}
	if req.TargetKind == "external" && req.LoadOrigin == "auto" {
		req.LoadOrigin = "server"
	}
	if strings.TrimSpace(req.TokenizerSource) == "" {
		// No source named: the client's own reference stands, and a managed
		// target with no reference uses its declared tokenizer or model repository.
		if req.TargetKind == "instance" && strings.TrimSpace(req.TokenizerRef) == "" && targetDeployment != nil && targetModel != nil {
			req.TokenizerRef = tokenizerRefForModel(targetModel)
			if declared := a.declaredBenchmarkTokenizer(targetDeployment, targetModel); declared != "" {
				req.TokenizerRef = declared
			}
		}
	} else {
		resolved, err := a.resolveBenchmarkTokenizer(r.Context(), benchmarkTokenizerRequest{
			Source:     strings.TrimSpace(req.TokenizerSource),
			Reference:  req.TokenizerRef,
			TargetKind: req.TargetKind,
			LoadOrigin: req.LoadOrigin,
			Deployment: targetDeployment,
			Node:       targetNode,
		})
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		req.TokenizerRef = resolved
	}
	// The stored reference is the one checked: no surrounding space for a
	// reader to strip differently.
	req.TokenizerRef = strings.TrimSpace(req.TokenizerRef)
	if err := a.checkBenchmarkTokenizerFile(r.Context(), req.TokenizerRef, req.LoadOrigin); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if datasetConfig.Kind == "agentic" {
		if strings.TrimSpace(req.TokenizerRef) == "" {
			writeProductError(w, 400, ErrorBenchmarkAgenticTokenizer, "agentic workload requires a tokenizer: upload a tokenizer.json or name the model repository", nil)
			return
		}
		req.Dataset, _ = json.Marshal(datasetConfig)
	}
	loadWarnings, err := a.benchmarkLoadSupport(req.LoadOrigin, req.Search)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	targetSnapshot, err := benchexec.TargetSnapshot(ctxSnapshotReader{ctx: r.Context(), st: a.d.Store}, benchexec.SnapshotInput{
		TargetKind: req.TargetKind, Entry: entry, BaseURL: req.BaseURL, Model: req.Model, LoadOrigin: req.LoadOrigin, NumGPUs: req.NumGPUs,
		Deployment: targetDeployment, Leader: targetInstance, Instances: targetInstances,
	})
	if err != nil {
		writeProductError(w, 500, ErrorBenchmarkTargetSnapshotFailed, fmt.Sprintf("snapshot benchmark target: %v", err), nil)
		return
	}
	encryptedKey, err := store.EncryptAIKey(a.d.AISecretbox, req.APIKey)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	// The store decides, in the transaction that inserts it, whether the run
	// starts, queues or is refused (ADR 0124 decision 4). The run is the
	// caller's tenant's and records the caller as its creator (ADR 0099
	// decision 1).
	claims, _ := a.claimsFromRequest(r)
	run, err := a.inTenant(r).CreateBenchmarkRunContext(r.Context(), &store.BenchmarkRun{CreatedBy: claims.UserID, Name: req.Name, TargetKind: req.TargetKind, DeploymentID: req.DeploymentID, InstanceUUID: instanceUUID, BaseURL: req.BaseURL, APIKey: encryptedKey, Model: req.Model, LoadOrigin: req.LoadOrigin, PriorityClass: req.PriorityClass, NumGPUs: req.NumGPUs, Dataset: string(req.Dataset), Mode: req.Mode, Search: string(req.Search), TokenizerRef: req.TokenizerRef, TargetSnapshot: targetSnapshot, KeepDetail: req.KeepDetail, DetailCapMB: req.DetailCapMB}, policy)
	var conflict *store.BenchmarkConflictError
	if errors.As(err, &conflict) {
		writeBenchmarkConflict(w, req.LoadOrigin, conflict)
		return
	}
	if writeTenantDisabled(w, err) {
		return
	}
	if errors.Is(err, store.ErrPriorityClassGone) {
		writeProductError(w, http.StatusBadRequest, messages.ErrorPriorityClassNotFound, "no request priority class is named "+req.PriorityClass, nil)
		return
	}
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	for _, warning := range loadWarnings {
		_ = a.d.Store.AddBenchmarkWarningContext(r.Context(), run.ID, warning)
	}
	// An admitted agent-origin run reaches its node through desired state;
	// a server-origin one is claimed by the leader's executor, which the
	// creation event wakes. A queued run waits for the admission loop.
	if run.State == "pending" && req.LoadOrigin != "server" && a.d.NodeSync != nil {
		_ = a.d.NodeSync.SyncNodeContext(r.Context(), req.LoadOrigin)
	}
	out, err := a.oneBenchmarkDTOContext(r.Context(), run, false)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 202, a.benchmarkAnswer(r, out))
}

func (a *apiHandlers) probeExternalBenchmark(ctx context.Context, origin, baseURL, apiKey string) error {
	if origin == "auto" {
		origin = "server"
	}
	if origin != "" && origin != "server" {
		if a.d.CallNode == nil {
			return productError(ErrorBenchmarkAgentRPCUnavailable, "agent RPC unavailable", nil)
		}
		raw, err := a.d.CallNode(ctx, origin, proto.RPCBenchProbe, map[string]string{"url": strings.TrimRight(baseURL, "/"), "api_key": apiKey})
		if err != nil {
			return err
		}
		var body struct {
			Data []loadgen.Model `json:"data"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			return err
		}
		if len(body.Data) == 0 {
			return productError(ErrorBenchmarkModelsEmpty, "models endpoint returned no models", nil)
		}
		return nil
	}
	client := &http.Client{Transport: a.outboundTransport(), Timeout: 30 * time.Second}
	defer client.CloseIdleConnections()
	models, err := (loadgen.Client{HTTP: client, BaseURL: strings.TrimRight(baseURL, "/"), APIKey: apiKey}).Models(ctx)
	if err != nil {
		return err
	}
	if len(models) == 0 {
		return productError(ErrorBenchmarkModelsEmpty, "models endpoint returned no models", nil)
	}
	return nil
}
func (a *apiHandlers) cancelBenchmark(w http.ResponseWriter, r *http.Request) {
	id := parseUint(chi.URLParam(r, "id"))
	tenant := a.inTenant(r)
	run, err := tenant.GetBenchmarkRun(id)
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	if run.State == "done" || run.State == "failed" || run.State == "canceled" {
		out, err := a.oneBenchmarkDTOContext(r.Context(), run, false)
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		writeJSON(w, 200, a.benchmarkAnswer(r, out))
		return
	}
	if err := tenant.CancelBenchmarkRun(id, "canceled by user"); err != nil {
		writeErr(w, 500, err)
		return
	}
	var stopErr error
	switch {
	case run.State == "queued":
		// Nothing executes a queued run: canceling it is the write alone.
	case run.LoadOrigin == "server":
		stopErr = a.cancelServerBenchmark(id)
	default:
		stopErr = a.cancelAgentBenchmark(r.Context(), run.LoadOrigin, id)
		// A full desired-state sync excludes the now-terminal run. It is the
		// reconnect/fallback convergence path in addition to the acknowledged
		// cancellation RPC used for an online agent.
		if a.d.NodeSync != nil {
			// The acknowledged RPC determines whether execution stopped. This
			// best-effort full sync preserves desired-state convergence if the
			// session disconnects immediately after acknowledging cancellation.
			_ = a.d.NodeSync.SyncNodeContext(r.Context(), run.LoadOrigin)
		}
	}
	updated, getErr := tenant.GetBenchmarkRun(id)
	if getErr != nil {
		writeErr(w, 500, getErr)
		return
	}
	if stopErr != nil {
		// The run is already marked canceled: not a 503 (ADR 0147
		// decision 2).
		writeProductError(
			w,
			http.StatusInternalServerError,
			ErrorBenchmarkCancelUnconfirmed,
			fmt.Sprintf("benchmark %d was marked canceled, but execution stop was not confirmed: %v", id, stopErr),
			map[string]any{"run_id": id, "detail": stopErr.Error()},
		)
		return
	}
	out, err := a.oneBenchmarkDTOContext(r.Context(), updated, false)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, a.benchmarkAnswer(r, out))
}

func (a *apiHandlers) cancelServerBenchmark(id uint) error {
	if a.d.Benchmarks.Executions == nil {
		return nil
	}
	return a.d.Benchmarks.Executions.Cancel(id)
}

func (a *apiHandlers) cancelAgentBenchmark(parent context.Context, nodeUUID string, id uint) error {
	if a.d.CallNode == nil {
		return errors.New("agent cancellation RPC unavailable")
	}
	ctx, cancel := context.WithTimeout(parent, benchexec.CancelTimeout)
	defer cancel()
	raw, err := a.d.CallNode(ctx, nodeUUID, proto.RPCBenchCancel, proto.BenchmarkCancelParams{ID: id})
	if err != nil {
		return fmt.Errorf("agent %s: %w", nodeUUID, err)
	}
	var result proto.BenchmarkCancelResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("agent %s returned invalid cancellation acknowledgement: %w", nodeUUID, err)
	}
	if result.ID != id || result.State != "canceled" || result.Running {
		return fmt.Errorf("agent %s returned an invalid cancellation acknowledgement for benchmark %d", nodeUUID, id)
	}
	return nil
}
func (a *apiHandlers) probeBenchmark(w http.ResponseWriter, r *http.Request) {
	if a.d.CallNode == nil {
		writeUnavailable(w, ErrorBenchmarkAgentRPCUnavailable, "agent RPC unavailable", nil)
		return
	}
	var req struct {
		NodeUUID string `json:"node_uuid"`
		URL      string `json:"url"`
		APIKey   string `json:"api_key"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	normalizedURL, _ := loadgen.NormalizeBaseURL(req.URL)
	raw, err := a.d.CallNode(r.Context(), req.NodeUUID, proto.RPCBenchProbe, map[string]string{"url": normalizedURL, "api_key": req.APIKey})
	if err != nil {
		writeBenchmarkProbeError(w, err, normalizedURL)
		return
	}
	writeJSON(w, 200, json.RawMessage(raw))
}

func (a *apiHandlers) listBenchmarkModels(w http.ResponseWriter, r *http.Request) {
	var req struct {
		NodeUUID string `json:"node_uuid"`
		URL      string `json:"url"`
		APIKey   string `json:"api_key"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.URL) == "" {
		writeProductError(w, 400, ErrorBenchmarkURLRequired, "url required", nil)
		return
	}
	normalizedURL, _ := loadgen.NormalizeBaseURL(req.URL)
	if req.NodeUUID == "auto" {
		req.NodeUUID = "server"
	}
	if req.NodeUUID != "" && req.NodeUUID != "server" {
		if a.d.CallNode == nil {
			writeUnavailable(w, ErrorBenchmarkAgentRPCUnavailable, "agent RPC unavailable", nil)
			return
		}
		raw, err := a.d.CallNode(r.Context(), req.NodeUUID, proto.RPCBenchProbe, map[string]string{"url": normalizedURL, "api_key": req.APIKey})
		if err != nil {
			writeBenchmarkProbeError(w, err, normalizedURL)
			return
		}
		var body struct {
			Data []loadgen.Model `json:"data"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			writeErr(w, 409, err)
			return
		}
		out := benchmarkModelsDTO{Models: make([]string, 0, len(body.Data)), NormalizedURL: normalizedURL}
		for _, m := range body.Data {
			if m.ID != "" {
				out.Models = append(out.Models, m.ID)
			}
		}
		if len(out.Models) == 0 {
			writeProductError(w, 409, ErrorBenchmarkModelsEmpty, "models endpoint returned no models", nil)
			return
		}
		writeJSON(w, 200, out)
		return
	}
	client := &http.Client{Transport: a.outboundTransport(), Timeout: 30 * time.Second}
	defer client.CloseIdleConnections()
	models, err := (loadgen.Client{HTTP: client, BaseURL: normalizedURL, APIKey: req.APIKey}).Models(r.Context())
	if err != nil {
		writeBenchmarkProbeError(w, err, normalizedURL)
		return
	}
	out := benchmarkModelsDTO{Models: make([]string, 0, len(models)), NormalizedURL: normalizedURL}
	for _, m := range models {
		if m.ID != "" {
			out.Models = append(out.Models, m.ID)
		}
	}
	writeJSON(w, 200, out)
}

func writeBenchmarkProbeError(w http.ResponseWriter, err error, normalizedURL string) {
	var refusal *messages.Refusal
	if errors.As(err, &refusal) {
		writeErr(w, http.StatusServiceUnavailable, err)
		return
	}
	if errors.Is(err, loadgen.ErrModelsEndpointNotFound) || errors.Is(err, proto.ErrBenchEndpointNotFound) {
		writeProductError(w, http.StatusConflict, ErrorBenchmarkEndpointNotFound, "The models endpoint was not found. Confirm that the URL is the root of an OpenAI-compatible endpoint.", map[string]any{"url": normalizedURL, "detail": "the endpoint could not be probed"})
		return
	}
	writeProductError(w, http.StatusConflict, ErrorBenchmarkProbeFailed, "The benchmark endpoint probe failed", map[string]any{"url": normalizedURL, "detail": "the endpoint could not be probed"})
}

func (a *apiHandlers) importBenchmarkTokenizer(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(a.d.Benchmarks.ArtifactDir) == "" {
		writeUnavailable(w, ErrorBenchmarkArtifactDirUnavailable, "benchmark artifact directory unavailable", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 20<<20)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if len(raw) == 0 {
		writeProductError(w, http.StatusBadRequest, ErrorBenchmarkTokenizerEmpty, "tokenizer file is empty", nil)
		return
	}
	ext, ok := tokenizerFileKind(raw)
	if !ok {
		writeProductError(w, http.StatusBadRequest, ErrorBenchmarkTokenizerUnsupported, "file is not a supported tokenizer.json or tiktoken vocabulary", nil)
		return
	}
	name, err := a.storeBenchmarkTokenizer(r.Context(), raw, ext)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"tokenizer_ref": benchrun.ArtifactTokenizerRef(name), "name": name})
}

// tokenizerRefForModel names the repository a benchmark can download this
// model's tokenizer from. Only the two repository APIs can serve one by
// repository id; a plain HTTP directory and a node-local path have no such
// reference, so they leave it empty and the caller falls back to an uploaded
// tokenizer or to none.
func tokenizerRefForModel(model *store.Model) string {
	if model == nil {
		return ""
	}
	scheme := map[string]string{"huggingface": "hf", "modelscope": "ms"}[model.Source]
	if scheme == "" || strings.TrimSpace(model.SourceID) == "" {
		return ""
	}
	return scheme + "://" + model.SourceID
}
