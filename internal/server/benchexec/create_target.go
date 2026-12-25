package benchexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// TargetDeployments reads a deployment and its instances in the caller's
// tenant; *store.TenantStore is one.
type TargetDeployments interface {
	DeploymentContext(ctx context.Context, id uint) (*store.Deployment, error)
	InstancesForDeploymentContext(ctx context.Context, depID uint) ([]store.Instance, error)
}

// TargetRows reads the models and nodes a target names, which belong to no
// tenant; *store.Store is one.
type TargetRows interface {
	GetModelContext(ctx context.Context, id uint) (*store.Model, error)
	NodeByIDContext(ctx context.Context, id uint) (*store.Node, error)
}

// Credential answers what a run through the gateway is sent with, on behalf
// of the caller who creates it; ErrNoCaller when the request names none. It
// is a secret: it goes into Target.APIKey and nowhere else, no error text
// included.
type Credential func() (string, error)

// ErrNoCaller is Credential's answer for a request that names no caller.
var ErrNoCaller = errors.New("the request names no caller")

// Target is where a run of a managed deployment sends its load, and what the
// snapshot records about it.
type Target struct {
	Deployment *store.Deployment
	Model      *store.Model // nil: the deployment's model has no record
	Instances  []store.Instance
	Instance   *store.Instance // the instance measured, or the one describing a gateway run
	Node       *store.Node     // that instance's node; nil: it has no record (a gateway run only)

	// Entry is EntryGateway or EntryInstance, Origin "server" or the uuid of
	// the node the load comes from.
	Entry, Origin, BaseURL string
	// APIKey is what the entry demands, "" for nothing.
	APIKey string
	// NumGPUs is how many GPUs the target serves from, 0 when not known.
	NumGPUs int
}

// Targets is the use case of resolving the managed target of a new run.
type Targets struct {
	deployments TargetDeployments
	rows        TargetRows
	credential  Credential
	loopback    func() string
}

// NewTargets resolves targets among a tenant's deployments. credential and
// loopback, the address the server reaches itself on ("" for none), are asked
// only for a run through the gateway, once the instance describing it is
// found.
func NewTargets(deployments TargetDeployments, rows TargetRows, credential Credential, loopback func() string) *Targets {
	return &Targets{deployments: deployments, rows: rows, credential: credential, loopback: loopback}
}

// Resolve picks the entry for the deployment id. No instance named: the
// gateway from the server, unless a node origin asks for the direct path of
// an instance on that node. An instance named: that instance, directly, from
// its own node, the only place its port is reachable without the gateway.
//
// It is KindInvalid for a deployment that is not active in the tenant or
// does not answer Chat Completions, and for a named instance measured from
// elsewhere; KindConflict when nothing it could measure is serving;
// KindUnauthenticated when the gateway's credential has no caller; and
// KindUnavailable, a refusal before work, when the server cannot reach
// itself. It writes nothing.
func (t *Targets) Resolve(ctx context.Context, id uint, instanceUUID, origin string) (Target, error) {
	dep, err := t.deployments.DeploymentContext(ctx, id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return Target{}, internal(err)
	}
	// Another tenant's deployment answers as a missing one does (ADR 0099
	// decision 6).
	if err != nil || dep.State != store.DeployActive {
		return Target{}, invalid(productError(messages.ErrorBenchmarkTargetInactive, "target deployment is not active", nil))
	}
	// Both the gateway and direct benchmark paths send Chat Completions.
	// Use the model's current contract just as the proxy does; a ready HTTP
	// container does not imply that it exposes this operation.
	var model *store.Model
	if dep.ModelID != 0 {
		if model, err = t.rows.GetModelContext(ctx, dep.ModelID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return Target{}, internal(err)
		}
	}
	if !inferenceapi.AllowsContractRequest(inferenceapi.ModelContract(model), "POST", "/v1/chat/completions") {
		return Target{}, invalid(productError(messages.ErrorBenchmarkChatRequired, "benchmark target must declare the Chat Completions operation", nil))
	}
	instances, err := t.deployments.InstancesForDeploymentContext(ctx, dep.ID)
	if err != nil {
		return Target{}, internal(err)
	}
	target := Target{Deployment: dep, Model: model, Instances: instances}
	for i := range instances {
		if instances[i].State == proto.InstRunning && !planning.InstanceAsleep(&instances[i]) {
			target.NumGPUs += instanceGPUCount(instances[i])
		}
	}
	instanceUUID, origin = strings.TrimSpace(instanceUUID), strings.TrimSpace(origin)
	switch {
	case instanceUUID != "":
		return t.named(ctx, target, instanceUUID, origin)
	case origin != "" && origin != "auto" && origin != "server":
		return t.onNode(ctx, target, origin)
	}
	return t.throughGateway(ctx, target)
}

// named aims at the one instance uuid, whatever its role or rank, and counts
// its GPUs alone.
func (t *Targets) named(ctx context.Context, target Target, uuid, origin string) (Target, error) {
	instance := instanceNamed(target.Instances, uuid)
	if instance == nil || !serving(instance) {
		return Target{}, notServing("the named instance is not awake and running")
	}
	node, err := t.node(ctx, instance)
	if err != nil {
		return Target{}, err
	}
	if node == nil || (origin != "" && origin != "auto" && origin != node.UUID) {
		return Target{}, invalid(productError(messages.ErrorBenchmarkInstanceOrigin, "a single instance is measured from its own node", nil))
	}
	target.NumGPUs = instanceGPUCount(*instance)
	return target.direct(instance, node), nil
}

// onNode aims at an instance on the node origin that leads and answers chat:
// on a PD deployment, the decode role.
func (t *Targets) onNode(ctx context.Context, target Target, origin string) (Target, error) {
	for i := range target.Instances {
		instance := &target.Instances[i]
		if !serving(instance) || instance.NodeRank != 0 || (instance.Role != "" && instance.Role != pdmode.RoleDecode) {
			continue
		}
		node, err := t.node(ctx, instance)
		if err != nil {
			return Target{}, err
		}
		if node != nil && node.UUID == origin {
			return target.direct(instance, node), nil
		}
	}
	return Target{}, notServing("no instance of the target deployment is awake and running on the load origin node")
}

// throughGateway aims at the server's own authenticated entry to the /v1
// gateway over loopback, so no address it is known by elsewhere matters. The
// deployment's current leader only describes the run.
func (t *Targets) throughGateway(ctx context.Context, target Target) (Target, error) {
	leader := currentLeader(target.Instances)
	if leader == nil {
		return Target{}, notServing("target deployment leader is not awake and running")
	}
	node, err := t.node(ctx, leader)
	if err != nil {
		return Target{}, err
	}
	credential, err := t.credential()
	if errors.Is(err, ErrNoCaller) {
		return Target{}, unauthenticated(productError(messages.ErrorAuthenticationRequired, "authentication required", nil))
	}
	if err != nil {
		return Target{}, internal(productError(messages.ErrorBenchmarkServerOriginUnavailable, err.Error(), nil))
	}
	loopback := strings.TrimRight(strings.TrimSpace(t.loopback()), "/")
	if loopback == "" {
		// Nothing was resolved, let alone run: a refusal before work.
		return Target{}, unavailable(messages.Persistent(messages.ErrorBenchmarkServerOriginUnavailable, nil, "the server binds no port it can reach itself on"))
	}
	target.Instance, target.Node = leader, node
	target.Entry, target.Origin = EntryGateway, "server"
	target.BaseURL, target.APIKey = loopback+"/api/v1/playground", credential
	return target, nil
}

// node is the node an instance is on, nil when it has no record.
func (t *Targets) node(ctx context.Context, instance *store.Instance) (*store.Node, error) {
	node, err := t.rows.NodeByIDContext(ctx, instance.NodeID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, internal(err)
	}
	return node, nil
}

// direct is t aimed at instance from its own node.
func (t Target) direct(instance *store.Instance, node *store.Node) Target {
	t.Instance, t.Node = instance, node
	t.Entry, t.Origin = EntryInstance, node.UUID
	t.BaseURL = fmt.Sprintf("http://127.0.0.1:%d", instance.APIPort)
	t.APIKey = instanceEngineAPIKey(t.Deployment, instance)
	return t
}

func notServing(fallback string) error {
	return conflict(productError(messages.ErrorBenchmarkLeaderNotRunning, fallback, nil))
}

// serving is judged by planning.InstanceAsleep, not the reported level: an
// instance under a sleep order its engine has not carried out is already
// refused by the gateway, so counting it as a benchmark candidate picks a
// replica that answers 503. The button stays enabled for a partly asleep
// running row, which is exactly when this distinction shows.
func serving(instance *store.Instance) bool {
	return instance.State == proto.InstRunning && !planning.InstanceAsleep(instance) && !instance.Headless && instance.APIPort > 0
}

// instanceEngineAPIKey is the key the instance's engine demands of a
// benchmark that loads it directly, "" for none (deploy.InstanceEngineAPIKey).
func instanceEngineAPIKey(dep *store.Deployment, instance *store.Instance) string {
	var desired proto.InstanceDesiredState
	if json.Unmarshal([]byte(instance.DesiredStateJSON), &desired) != nil {
		return ""
	}
	return deploy.InstanceEngineAPIKey(dep.Engine, desired)
}

func instanceGPUCount(inst store.Instance) int {
	var indexes []int
	if json.Unmarshal([]byte(inst.GPUIndexes), &indexes) == nil && len(indexes) > 0 {
		return len(indexes)
	}
	var spec proto.InstanceDesiredState
	if json.Unmarshal([]byte(inst.DesiredStateJSON), &spec) == nil {
		return len(spec.GPUIndexes)
	}
	return 0
}
