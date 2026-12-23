// Package benchexec admits queued benchmark runs and executes the
// server-origin ones, only on the leader and only within its term (ADR 0124
// decision 6). It owns the target snapshot both a create and an admission
// take.
//
// It also holds the use cases of canceling and of deleting a run (Canceler,
// Deleter), which run on whichever member answers the request, in its
// tenant, and the rules a new run's request is checked by before anything is
// asked of its endpoint or written (CheckDataset, CheckLoad, ConflictPolicy)
// and, once its load node is known, against that node (CheckLoadSupport).
// Targets resolves the managed target of a new run, and CheckPriorityClass
// checks the class it names against it; the credential a run through the
// gateway is sent with is passed in as a function. A refusal carries a Kind,
// which the API maps onto an HTTP status.
package benchexec

import (
	"context"
	"encoding/json"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Entries of a managed target, recorded in the snapshot so a result says what
// it measured.
const (
	// EntryGateway measures the deployment the way clients reach it: the /v1
	// gateway, from the server, with its load balancing and, for a PD
	// deployment, its two-stage handoff.
	EntryGateway = "gateway"
	// EntryInstance measures one instance directly from its node. On a PD
	// deployment that is not an end-to-end result: a prefill instance
	// answers like an ordinary engine and a decode instance computes the
	// prefill itself.
	EntryInstance = "instance"
)

// Snapshot is what a run records about its target: what it measures, taken
// when the run is admitted (ADR 0124 decision 5), the JSON of
// BenchmarkRun.TargetSnapshot.
type Snapshot struct {
	TargetKind string `json:"target_kind"`
	// Entry is gateway or instance for a managed target; Role is the PD role
	// of a directly measured instance, whose result is then not end-to-end.
	Entry          string `json:"entry,omitempty"`
	Role           string `json:"role,omitempty"`
	DeploymentID   uint   `json:"deployment_id,omitempty"`
	DeploymentName string `json:"deployment_name,omitempty"`
	InstanceUUID   string `json:"instance_uuid,omitempty"`
	ServedName     string `json:"served_name,omitempty"`
	Model          string `json:"model"`
	ModelSourceID  string `json:"model_source_id,omitempty"`
	BaseURL        string `json:"base_url,omitempty"`
	LoadOrigin     string `json:"load_origin"`
	Engine         string `json:"engine,omitempty"`
	// PriorityScheduling says whether the measured instance was launched
	// with its engine's priority scheduling, so a requested class orders its
	// requests; absent for an external endpoint and runs from before it.
	PriorityScheduling *bool             `json:"priority_scheduling,omitempty"`
	Image              string            `json:"image,omitempty"`
	CommandMode        string            `json:"command_mode,omitempty"`
	Entrypoint         []string          `json:"entrypoint,omitempty"`
	Argv               []string          `json:"argv,omitempty"`
	Env                map[string]string `json:"env,omitempty"`
	DockerArgs         []string          `json:"docker_args,omitempty"`
	// ContainerLimits are the CPU and memory limits the measured instance
	// was launched with (ADR 0121); absent for an external endpoint and runs
	// from before it, which are unknown, not unlimited.
	ContainerLimits *ContainerLimits `json:"container_limits,omitempty"`
	GPUIndexes      []int            `json:"gpu_indexes,omitempty"`
	GPUs            []SnapshotGPU    `json:"gpus,omitempty"`
	NumGPUs         int              `json:"num_gpus"`
	TensorParallel  int              `json:"tensor_parallel,omitempty"`
	NodeID          uint             `json:"node_id,omitempty"`
	NodeName        string           `json:"node_name,omitempty"`
}

// ContainerLimits is the launch's resolved container limits, as
// configured, not a cgroup reading. A zero value is no limit; each source
// names the layer it came from (proto.ContainerResourceSource*).
type ContainerLimits struct {
	CPUMillis    int64  `json:"cpu_millis"`
	MemoryBytes  int64  `json:"memory_bytes"`
	CPUSource    string `json:"cpu_source"`
	MemorySource string `json:"memory_source"`
}

// launchContainerLimits reads the limits a recorded launch was resolved with.
// A launch resolved since limits were typed carries them in Resources, nil
// being none. One from before that stated a limit only in its docker args
// records none here: whether those args took effect depends on the runtime
// (udocker and the host runtime never applied them), and a configured value
// is not an applied one (docs/dev/benchmark-reporting-standard.md). The raw
// docker args stay in the same snapshot.
func launchContainerLimits(spec proto.InstanceDesiredState) *ContainerLimits {
	r := spec.Resources
	if r == nil && deploy.DockerArgsStateResourceLimits(spec.DockerArgs) {
		return nil
	}
	limits := &ContainerLimits{CPUSource: proto.ContainerResourceSourceNone, MemorySource: proto.ContainerResourceSourceNone}
	if r == nil {
		return limits
	}
	if r.CPUMillis > 0 {
		limits.CPUMillis, limits.CPUSource = r.CPUMillis, r.CPUSource
	}
	if r.MemoryBytes > 0 {
		limits.MemoryBytes, limits.MemorySource = r.MemoryBytes, r.MemorySource
	}
	return limits
}

// SnapshotGPU is one card the measured deployment was serving from.
type SnapshotGPU struct {
	Index    int    `json:"index"`
	Name     string `json:"name,omitempty"`
	ArchID   string `json:"arch_id,omitempty"`
	Vendor   string `json:"vendor,omitempty"`
	UUID     string `json:"uuid,omitempty"`
	NodeID   uint   `json:"node_id,omitempty"`
	NodeName string `json:"node_name,omitempty"`
}

var benchmarkSensitiveEnvSuffixes = []string{
	"TOKEN", "PASSWORD", "SECRET", "API_KEY", "ACCESS_KEY", "PRIVATE_KEY", "CREDENTIAL", "CREDENTIALS",
}

func redactBenchmarkEnv(env map[string]string) map[string]string {
	if len(env) == 0 {
		return nil
	}
	out := make(map[string]string, len(env))
	for key, value := range env {
		upper := strings.ToUpper(strings.TrimSpace(key))
		for _, suffix := range benchmarkSensitiveEnvSuffixes {
			if strings.HasSuffix(upper, suffix) {
				value = "<redacted>"
				break
			}
		}
		out[key] = value
	}
	return out
}

// benchmarkTensorParallel reads the deployment's tensor-parallel degree out of
// its own argv (deploy.TensorParallelFromArgv: the flag spellings come from
// the engine rather than a list restated here), falling back to the GPU count.
func benchmarkTensorParallel(engine string, argv []string, fallback int) int {
	if tp, ok := deploy.TensorParallelFromArgv(engine, argv); ok {
		return tp
	}
	if fallback > 0 {
		return fallback
	}
	return 1
}

func displayBenchmarkNodeName(node *store.Node) string {
	if node == nil {
		return ""
	}
	if strings.TrimSpace(node.Name) != "" {
		return node.Name
	}
	if strings.TrimSpace(node.Hostname) != "" {
		return node.Hostname
	}
	return node.UUID
}

// SnapshotInput is the resolved target a snapshot describes.
type SnapshotInput struct {
	TargetKind, Entry, BaseURL, Model, LoadOrigin string
	NumGPUs                                       int
	Deployment                                    *store.Deployment
	// Leader is the instance the snapshot describes: the measured one, or
	// the deployment's leader for a gateway run.
	Leader    *store.Instance
	Instances []store.Instance
}

// SnapshotReader is what taking a snapshot reads beyond its input.
type SnapshotReader interface {
	GetModel(id uint) (*store.Model, error)
	NodeByID(id uint) (*store.Node, error)
}

// TargetSnapshotContext is TargetSnapshot with its reads bounded by ctx, a
// request's, so that waiting for them stays inside its admission wait.
func TargetSnapshotContext(ctx context.Context, rows TargetRows, in SnapshotInput) (string, error) {
	return TargetSnapshot(boundRows{ctx: ctx, rows: rows}, in)
}

// boundRows is a SnapshotReader whose reads end with ctx.
type boundRows struct {
	ctx  context.Context
	rows TargetRows
}

func (r boundRows) GetModel(id uint) (*store.Model, error) { return r.rows.GetModelContext(r.ctx, id) }

func (r boundRows) NodeByID(id uint) (*store.Node, error) { return r.rows.NodeByIDContext(r.ctx, id) }

// TargetSnapshot takes the snapshot of a resolved target, as JSON.
func TargetSnapshot(st SnapshotReader, in SnapshotInput) (string, error) {
	targetKind, entry, baseURL, model, loadOrigin, numGPUs := in.TargetKind, in.Entry, in.BaseURL, in.Model, in.LoadOrigin, in.NumGPUs
	dep, leader, instances := in.Deployment, in.Leader, in.Instances
	snapshot := Snapshot{TargetKind: targetKind, Entry: entry, BaseURL: baseURL, Model: model, LoadOrigin: loadOrigin, NumGPUs: numGPUs}
	if entry == EntryInstance && leader != nil {
		snapshot.Role = leader.Role
	}
	if dep == nil || leader == nil {
		raw, err := json.Marshal(snapshot)
		return string(raw), err
	}
	snapshot.DeploymentID = dep.ID
	snapshot.DeploymentName = dep.Name
	snapshot.InstanceUUID = leader.UUID
	snapshot.ServedName = dep.ServedName
	if storedModel, err := st.GetModel(dep.ModelID); err == nil {
		snapshot.ModelSourceID = storedModel.SourceID
	}
	var spec proto.InstanceDesiredState
	if strings.TrimSpace(leader.DesiredStateJSON) != "" {
		if err := json.Unmarshal([]byte(leader.DesiredStateJSON), &spec); err != nil {
			return "", err
		}
	}
	if spec.Engine == "" {
		spec.Engine = dep.Engine
	}
	if spec.Image == "" {
		spec.Image = leader.Image
		if spec.Image == "" {
			spec.Image = dep.Image
		}
	}
	if len(spec.GPUIndexes) == 0 && leader.GPUIndexes != "" {
		if err := json.Unmarshal([]byte(leader.GPUIndexes), &spec.GPUIndexes); err != nil {
			return "", err
		}
	}
	snapshot.Engine = spec.Engine
	scheduling := deploy.SpecRunsPriority(leader.DesiredStateJSON)
	snapshot.PriorityScheduling = &scheduling
	snapshot.Image = spec.Image
	snapshot.CommandMode = spec.CommandMode
	snapshot.Entrypoint = append([]string(nil), spec.Entrypoint...)
	snapshot.Argv = append([]string(nil), spec.Argv...)
	snapshot.Env = redactBenchmarkEnv(spec.Env)
	snapshot.DockerArgs = append([]string(nil), spec.DockerArgs...)
	snapshot.ContainerLimits = launchContainerLimits(spec)
	snapshot.GPUIndexes = append([]int(nil), spec.GPUIndexes...)
	snapshot.TensorParallel = benchmarkTensorParallel(spec.Engine, spec.Argv, numGPUs)
	if node, err := st.NodeByID(leader.NodeID); err == nil {
		snapshot.NodeID = node.ID
		snapshot.NodeName = displayBenchmarkNodeName(node)
	}
	for _, instance := range instances {
		// planning.InstanceAsleep, not the reported level: a replica under a
		// sleep order is already refused by the gateway and holds no GPU it
		// would answer from.
		if instance.State != proto.InstRunning || planning.InstanceAsleep(&instance) {
			continue
		}
		node, err := st.NodeByID(instance.NodeID)
		if err != nil {
			continue
		}
		gpuByIndex := make(map[int]store.GPU, len(node.GPUs))
		for _, gpu := range node.OwnedGPUs() {
			gpuByIndex[gpu.Index] = gpu
		}
		var indexes []int
		if json.Unmarshal([]byte(instance.GPUIndexes), &indexes) != nil {
			var instanceSpec proto.InstanceDesiredState
			if json.Unmarshal([]byte(instance.DesiredStateJSON), &instanceSpec) == nil {
				indexes = instanceSpec.GPUIndexes
			}
		}
		for _, index := range indexes {
			gpu := gpuByIndex[index]
			snapshot.GPUs = append(snapshot.GPUs, SnapshotGPU{Index: index, Name: gpu.Name, ArchID: gpu.ArchID, Vendor: gpu.Vendor, UUID: gpu.UUID, NodeID: node.ID, NodeName: displayBenchmarkNodeName(node)})
		}
	}
	raw, err := json.Marshal(snapshot)
	return string(raw), err
}
