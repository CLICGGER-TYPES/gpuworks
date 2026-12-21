package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	serverdeploy "gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// instanceEngineAPIKey is the key the instance's engine demands of a
// benchmark that loads it directly, "" for none (deploy.InstanceEngineAPIKey).
func instanceEngineAPIKey(dep *store.Deployment, instance *store.Instance) string {
	var desired proto.InstanceDesiredState
	if json.Unmarshal([]byte(instance.DesiredStateJSON), &desired) != nil {
		return ""
	}
	return serverdeploy.InstanceEngineAPIKey(dep.Engine, desired)
}

// managedBenchmarkTarget is where a benchmark of a managed deployment sends
// its load, and what the snapshot records about it.
type managedBenchmarkTarget struct {
	deployment   *store.Deployment
	modelRow     *store.Model
	instances    []store.Instance
	instance     *store.Instance // the instance the snapshot describes
	node         *store.Node     // that instance's node
	baseURL      string
	model        string
	origin       string
	apiKey       string
	entry        string
	numGPUs      int
	instanceUUID string // the instance measured, or the one describing a gateway run
}

type benchmarkTargetError struct {
	status   int
	code     string
	fallback string
	err      error
}

func (e *benchmarkTargetError) write(w http.ResponseWriter) {
	if e.err != nil {
		writeErr(w, http.StatusInternalServerError, e.err)
		return
	}
	if e.status == http.StatusServiceUnavailable {
		// Nothing was resolved, let alone run: a refusal before work.
		writeUnavailable(w, e.code, e.fallback, nil)
		return
	}
	writeProductError(w, e.status, e.code, e.fallback, nil)
}

// ctxSnapshotReader binds benchexec.TargetSnapshot reads to the caller's
// request context and read pool so pre-work waits stay inside AdmissionWait.
type ctxSnapshotReader struct {
	ctx context.Context
	st  *store.Store
}

func (r ctxSnapshotReader) GetModel(id uint) (*store.Model, error) {
	return r.st.GetModelContext(r.ctx, id)
}

func (r ctxSnapshotReader) NodeByID(id uint) (*store.Node, error) {
	return r.st.NodeByIDContext(r.ctx, id)
}

// resolveManagedBenchmarkTarget picks the entry for a managed deployment. No
// instance named: the gateway from the server, unless a node origin asks for
// the direct path of an instance on that node. An instance named: that
// instance, directly, from its own node — the only place its port is reachable
// without the gateway.
func (a *apiHandlers) resolveManagedBenchmarkTarget(r *http.Request, deploymentID uint, instanceUUID, origin string) (managedBenchmarkTarget, *benchmarkTargetError) {
	// Only a deployment of the caller's tenant is a target: another
	// tenant's answers as a missing one does (ADR 0099 decision 6).
	ctx := r.Context()
	tenant := a.inTenant(r)
	dep, err := tenant.DeploymentContext(ctx, deploymentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return managedBenchmarkTarget{}, &benchmarkTargetError{status: http.StatusBadRequest, code: ErrorBenchmarkTargetInactive, fallback: "target deployment is not active"}
		}
		return managedBenchmarkTarget{}, &benchmarkTargetError{err: err}
	}
	if dep.State != store.DeployActive {
		return managedBenchmarkTarget{}, &benchmarkTargetError{status: http.StatusBadRequest, code: ErrorBenchmarkTargetInactive, fallback: "target deployment is not active"}
	}
	// Both the gateway and direct benchmark paths send Chat Completions.
	// Use the model's current contract just as the proxy does; a ready HTTP
	// container does not imply that it exposes this operation.
	var modelRow *store.Model
	if dep.ModelID != 0 {
		m, modelErr := a.d.Store.GetModelContext(ctx, dep.ModelID)
		if modelErr != nil && !errors.Is(modelErr, store.ErrNotFound) {
			return managedBenchmarkTarget{}, &benchmarkTargetError{err: modelErr}
		}
		modelRow = m
	}
	contract := inferenceapi.ModelContract(modelRow)
	if !inferenceapi.AllowsContractRequest(contract, http.MethodPost, "/v1/chat/completions") {
		return managedBenchmarkTarget{}, &benchmarkTargetError{status: http.StatusBadRequest, code: ErrorBenchmarkChatRequired, fallback: "benchmark target must declare the Chat Completions operation"}
	}
	insts, err := tenant.InstancesForDeploymentContext(ctx, dep.ID)
	if err != nil {
		return managedBenchmarkTarget{}, &benchmarkTargetError{err: err}
	}
	target := managedBenchmarkTarget{deployment: dep, modelRow: modelRow, instances: insts, model: dep.ServedName}
	// Serving is judged by planning.InstanceAsleep, not the reported level: an
	// instance under a sleep order its engine has not carried out is already
	// refused by the gateway, so counting it as a benchmark candidate picks a
	// replica that answers 503. The button stays enabled for a partly asleep
	// running row, which is exactly when this distinction shows.
	serving := func(inst *store.Instance) bool {
		return inst.State == proto.InstRunning && !planning.InstanceAsleep(inst) && !inst.Headless && inst.APIPort > 0
	}
	for i := range insts {
		if insts[i].State == proto.InstRunning && !planning.InstanceAsleep(&insts[i]) {
			target.numGPUs += instanceGPUCount(insts[i])
		}
	}
	instanceUUID, origin = strings.TrimSpace(instanceUUID), strings.TrimSpace(origin)
	if instanceUUID != "" {
		for i := range insts {
			if insts[i].UUID == instanceUUID && serving(&insts[i]) {
				target.instance = &insts[i]
			}
		}
		if target.instance == nil {
			return target, &benchmarkTargetError{status: http.StatusConflict, code: ErrorBenchmarkLeaderNotRunning, fallback: "the named instance is not awake and running"}
		}
		node, nodeErr := a.d.Store.NodeByIDContext(ctx, target.instance.NodeID)
		if nodeErr != nil && !errors.Is(nodeErr, store.ErrNotFound) {
			return target, &benchmarkTargetError{err: nodeErr}
		}
		target.node = node
		if target.node == nil || (origin != "" && origin != "auto" && origin != target.node.UUID) {
			return target, &benchmarkTargetError{status: http.StatusBadRequest, code: ErrorBenchmarkInstanceOrigin, fallback: "a single instance is measured from its own node"}
		}
		target.origin, target.entry, target.instanceUUID = target.node.UUID, benchexec.EntryInstance, instanceUUID
		target.baseURL = fmt.Sprintf("http://127.0.0.1:%d", target.instance.APIPort)
		target.apiKey = instanceEngineAPIKey(dep, target.instance)
		target.numGPUs = instanceGPUCount(*target.instance)
		return target, nil
	}
	if origin != "" && origin != "auto" && origin != "server" {
		// A node origin keeps the direct path it always had: an instance on
		// that node, the decode role on a PD deployment.
		for i := range insts {
			if !serving(&insts[i]) || insts[i].NodeRank != 0 || (insts[i].Role != "" && insts[i].Role != pdmode.RoleDecode) {
				continue
			}
			node, nodeErr := a.d.Store.NodeByIDContext(ctx, insts[i].NodeID)
			if nodeErr != nil && !errors.Is(nodeErr, store.ErrNotFound) {
				return target, &benchmarkTargetError{err: nodeErr}
			}
			if nodeErr == nil && node.UUID == origin {
				target.instance, target.node = &insts[i], node
				break
			}
		}
		if target.instance == nil {
			return target, &benchmarkTargetError{status: http.StatusConflict, code: ErrorBenchmarkLeaderNotRunning, fallback: "no instance of the target deployment is awake and running on the load origin node"}
		}
		target.origin, target.entry, target.instanceUUID = origin, benchexec.EntryInstance, target.instance.UUID
		target.baseURL = fmt.Sprintf("http://127.0.0.1:%d", target.instance.APIPort)
		target.apiKey = instanceEngineAPIKey(dep, target.instance)
		return target, nil
	}
	for i := range insts {
		if serving(&insts[i]) && insts[i].NodeRank == 0 && (insts[i].Role == "" || insts[i].Role == pdmode.RoleDecode) {
			target.instance = &insts[i]
			break
		}
	}
	if target.instance == nil {
		return target, &benchmarkTargetError{status: http.StatusConflict, code: ErrorBenchmarkLeaderNotRunning, fallback: "target deployment leader is not awake and running"}
	}
	node, nodeErr := a.d.Store.NodeByIDContext(ctx, target.instance.NodeID)
	if nodeErr != nil && !errors.Is(nodeErr, store.ErrNotFound) {
		return target, &benchmarkTargetError{err: nodeErr}
	}
	target.node = node
	claims, ok := a.claimsFromRequest(r)
	if !ok {
		return target, &benchmarkTargetError{status: http.StatusUnauthorized, code: ErrorAuthenticationRequired, fallback: "authentication required"}
	}
	token := auth.BearerToken(r.Header.Get("Authorization"))
	if !auth.IsPlatformToken(token) {
		token, err = a.d.AuthSigner.Sign(claims)
		if err != nil {
			return target, &benchmarkTargetError{status: http.StatusInternalServerError, code: ErrorBenchmarkServerOriginUnavailable, fallback: err.Error()}
		}
	}
	// The server calls its own authenticated internal entry to the /v1
	// gateway over loopback, so no address it is known by elsewhere matters.
	loopback := strings.TrimRight(strings.TrimSpace(a.serverSettings().LoopbackURL()), "/")
	if loopback == "" {
		return target, &benchmarkTargetError{status: http.StatusServiceUnavailable, code: ErrorBenchmarkServerOriginUnavailable, fallback: "the server binds no port it can reach itself on"}
	}
	target.origin, target.entry, target.instanceUUID = "server", benchexec.EntryGateway, target.instance.UUID
	target.baseURL, target.apiKey = loopback+"/api/v1/playground", token
	return target, nil
}
