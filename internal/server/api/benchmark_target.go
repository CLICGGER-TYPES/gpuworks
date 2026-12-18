package api

import (
	"fmt"
	"net/http"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// managedBenchmarkTarget is where a benchmark of a managed deployment sends
// its load, and what the snapshot records about it.
type managedBenchmarkTarget struct {
	deployment   *store.Deployment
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
}

func (e *benchmarkTargetError) write(w http.ResponseWriter) {
	if e.status == http.StatusServiceUnavailable {
		// Nothing was resolved, let alone run: a refusal before work.
		writeUnavailable(w, e.code, e.fallback, nil)
		return
	}
	writeProductError(w, e.status, e.code, e.fallback, nil)
}

// resolveManagedBenchmarkTarget picks the entry for a managed deployment. No
// instance named: the gateway from the server, unless a node origin asks for
// the direct path of an instance on that node. An instance named: that
// instance, directly, from its own node — the only place its port is reachable
// without the gateway.
func (a *apiHandlers) resolveManagedBenchmarkTarget(r *http.Request, deploymentID uint, instanceUUID, origin string) (managedBenchmarkTarget, *benchmarkTargetError) {
	// Only a deployment of the caller's tenant is a target: another
	// tenant's answers as a missing one does (ADR 0099 decision 6).
	tenant := a.inTenant(r)
	dep, err := tenant.Deployment(deploymentID)
	if err != nil || dep.State != store.DeployActive {
		return managedBenchmarkTarget{}, &benchmarkTargetError{http.StatusBadRequest, ErrorBenchmarkTargetInactive, "target deployment is not active"}
	}
	// Both the gateway and direct benchmark paths send Chat Completions.
	// Use the model's current contract just as the proxy does; a ready HTTP
	// container does not imply that it exposes this operation.
	contract := inferenceapi.ResolveDeploymentContract(a.d.Store, dep)
	if !inferenceapi.AllowsContractRequest(contract, http.MethodPost, "/v1/chat/completions") {
		return managedBenchmarkTarget{}, &benchmarkTargetError{http.StatusBadRequest, ErrorBenchmarkChatRequired, "benchmark target must declare the Chat Completions operation"}
	}
	insts, _ := tenant.InstancesForDeployment(dep.ID)
	target := managedBenchmarkTarget{deployment: dep, instances: insts, model: dep.ServedName}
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
			return target, &benchmarkTargetError{http.StatusConflict, ErrorBenchmarkLeaderNotRunning, "the named instance is not awake and running"}
		}
		target.node, _ = a.d.Store.NodeByID(target.instance.NodeID)
		if target.node == nil || (origin != "" && origin != "auto" && origin != target.node.UUID) {
			return target, &benchmarkTargetError{http.StatusBadRequest, ErrorBenchmarkInstanceOrigin, "a single instance is measured from its own node"}
		}
		target.origin, target.entry, target.instanceUUID = target.node.UUID, benchexec.EntryInstance, instanceUUID
		target.baseURL = fmt.Sprintf("http://127.0.0.1:%d", target.instance.APIPort)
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
			if node, err := a.d.Store.NodeByID(insts[i].NodeID); err == nil && node.UUID == origin {
				target.instance, target.node = &insts[i], node
				break
			}
		}
		if target.instance == nil {
			return target, &benchmarkTargetError{http.StatusConflict, ErrorBenchmarkLeaderNotRunning, "no instance of the target deployment is awake and running on the load origin node"}
		}
		target.origin, target.entry, target.instanceUUID = origin, benchexec.EntryInstance, target.instance.UUID
		target.baseURL = fmt.Sprintf("http://127.0.0.1:%d", target.instance.APIPort)
		return target, nil
	}
	for i := range insts {
		if serving(&insts[i]) && insts[i].NodeRank == 0 && (insts[i].Role == "" || insts[i].Role == pdmode.RoleDecode) {
			target.instance = &insts[i]
			break
		}
	}
	if target.instance == nil {
		return target, &benchmarkTargetError{http.StatusConflict, ErrorBenchmarkLeaderNotRunning, "target deployment leader is not awake and running"}
	}
	target.node, _ = a.d.Store.NodeByID(target.instance.NodeID)
	claims, ok := a.claimsFromRequest(r)
	if !ok {
		return target, &benchmarkTargetError{http.StatusUnauthorized, ErrorAuthenticationRequired, "authentication required"}
	}
	token := auth.BearerToken(r.Header.Get("Authorization"))
	if !auth.IsPlatformToken(token) {
		token, err = a.d.AuthSigner.Sign(claims)
		if err != nil {
			return target, &benchmarkTargetError{http.StatusInternalServerError, ErrorBenchmarkServerOriginUnavailable, err.Error()}
		}
	}
	// The server calls its own authenticated internal entry to the /v1
	// gateway over loopback, so no address it is known by elsewhere matters.
	loopback := strings.TrimRight(strings.TrimSpace(a.serverSettings().LoopbackURL()), "/")
	if loopback == "" {
		return target, &benchmarkTargetError{http.StatusServiceUnavailable, ErrorBenchmarkServerOriginUnavailable, "the server binds no port it can reach itself on"}
	}
	target.origin, target.entry, target.instanceUUID = "server", benchexec.EntryGateway, target.instance.UUID
	target.baseURL, target.apiKey = loopback+"/api/v1/playground", token
	return target, nil
}
