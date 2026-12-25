// Package plane is what the inference gateway needs from the control plane,
// as interfaces and plain data: the routing rows it serves from, the lookups a
// request still makes, the reports it sends back, and the few calls that need
// the control plane itself. The gateway holds these interfaces and pure value
// types only, never a store handle, store entity, agent hub, or event bus, so
// that what it serves from can later be supplied by another member or across a
// process boundary.
package plane

import (
	"encoding/json"
	"errors"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/priority"
	"gpuworks.ai/gpuworks/internal/server/tunnelerr"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// Topics and reasons of a Change the gateway tells apart. They equal the
// store's and the bus's own strings (storeplane's test holds them equal).
const (
	TopicDeployment        = "deployment"
	TopicInstance          = "instance"
	TopicNode              = "node"
	TopicNetwork           = "network"
	TopicModel             = "model"
	TopicInferenceTemplate = "inference_template"

	// ReasonProgress marks a change that only moved progress counters.
	ReasonProgress = "progress"
	// ReasonNodeStatus is a node's routine status report.
	ReasonNodeStatus = "status"
	// ReasonNodeScheduling is a change of a node's scheduling state.
	ReasonNodeScheduling = "scheduling"

	// Serving forward modes reported back to the control plane.
	ServingForwardDirect      = "direct"
	ServingForwardUnreachable = "unreachable"
)

// TenantID identifies a tenant within gateway routing.
type TenantID uint

// DefaultTenantID is the built-in default tenant.
const DefaultTenantID TenantID = auth.DefaultTenantID

// Sentinel errors returned across the plane boundary.
var (
	ErrNotFound            = errors.New("not found")
	ErrInvalidAPIKey       = auth.ErrInvalidAPIKey
	ErrUserDisabled        = auth.ErrUserDisabled
	ErrTenantDisabled      = auth.ErrTenantDisabled
	ErrDataLaneUnavailable = tunnelerr.ErrDataLaneUnavailable
)

// APIKeyIdentity is the resolved caller identity and deployment scope of an API key.
type APIKeyIdentity struct {
	KeyID       uint
	UserID      uint
	Role        string
	TenantID    uint
	Restricted  bool
	Deployments map[uint]struct{}
	Priority    priority.Binding
}

// Allows reports whether this API key may call deployment id.
func (i APIKeyIdentity) Allows(id uint) bool {
	if !i.Restricted {
		return true
	}
	_, ok := i.Deployments[id]
	return ok
}

// TemplateSpecKey identifies one catalog template spec for API contract lookup.
type TemplateSpecKey struct {
	TemplateID uint
	Source     string
	Name       string
}

// ServingForwardStatus is the gateway's last outcome reaching a node over its
// serving network.
type ServingForwardStatus struct {
	Mode   string    `json:"mode"`
	Reason string    `json:"reason,omitempty"`
	At     time.Time `json:"at"`
}

// Deployment is the gateway's store-free view of a deployment row.
type Deployment struct {
	ID                       uint     `json:"id"`
	TenantID                 TenantID `json:"tenant_id"`
	ModelID                  uint     `json:"model_id"`
	ServedName               string   `json:"served_name"`
	Engine                   string   `json:"engine"`
	NNodes                   int      `json:"nnodes"`
	RoutingPolicy            string   `json:"routing_policy"`
	Placement                string   `json:"placement"`
	ExtraArgs                string   `json:"extra_args"`
	QuickParams              string   `json:"quick_params"`
	CatalogSelectionSnapshot string   `json:"catalog_selection_snapshot"`
	TemplateID               uint     `json:"template_id"`
	TemplateSpecSource       string   `json:"template_spec_source"`
	TemplateSpecName         string   `json:"template_spec_name"`
	Sleepable                bool     `json:"sleepable"`
	YieldPolicy              string   `json:"yield_policy"`
	IdleSec                  int      `json:"idle_sec"`
	SleepLevelPref           string   `json:"sleep_level_pref"`
	MaxServeSec              int      `json:"max_serve_sec"`
	Unfinished               string   `json:"unfinished"`
	UnfinishedWaitSec        int      `json:"unfinished_wait_sec"`
	HoldMaxSec               int      `json:"hold_max_sec"`
	PriorityScheduling       bool     `json:"priority_scheduling"`
	TokenizeDisabled         bool     `json:"tokenize_disabled"`
}

// DeploymentSelectionSnapshot implements inferenceapi.DeploymentSnapshotSource.
func (d *Deployment) DeploymentSelectionSnapshot() string {
	if d == nil {
		return ""
	}
	return d.CatalogSelectionSnapshot
}

// Policy returns the deployment's normalized yield policy.
func (d *Deployment) Policy() yieldpolicy.Policy {
	if d == nil {
		return yieldpolicy.Policy{}.Normalize()
	}
	return yieldpolicy.Policy{
		Yield: d.YieldPolicy, IdleSec: d.IdleSec, SleepLevel: d.SleepLevelPref,
		MaxServeSec: d.MaxServeSec, Unfinished: d.Unfinished, UnfinishedWaitSec: d.UnfinishedWaitSec, HoldMaxSec: d.HoldMaxSec,
	}.Normalize()
}

// WakesOnRequest says whether a request for d wakes the sleeping instance in.
func (d *Deployment) WakesOnRequest(in *Instance) bool {
	return d != nil && in != nil && d.Sleepable && !in.SleepHeld
}

// Instance is the gateway's store-free view of an instance row.
type Instance struct {
	ID               uint     `json:"id"`
	TenantID         TenantID `json:"tenant_id"`
	UUID             string   `json:"uuid"`
	DeploymentID     uint     `json:"deployment_id"`
	NodeID           uint     `json:"node_id"`
	State            string   `json:"state"`
	APIPort          int      `json:"api_port"`
	Headless         bool     `json:"headless"`
	Role             string   `json:"role"`
	NNodes           int      `json:"nnodes"`
	NodeRank         int      `json:"node_rank"`
	DistGroup        string   `json:"dist_group"`
	DistAttempt      int      `json:"dist_attempt"`
	GPUIndexes       string   `json:"gpu_indexes"`
	ScheduleExpl     string   `json:"schedule_expl"`
	DesiredStateJSON string   `json:"desired_state_json"`
	SleepLevel       int      `json:"sleep_level"`
	SleepHeld        bool     `json:"sleep_held"`
	// Message and RuntimeFailure say why a failed attempt failed, and
	// FailedAt when: whether a unit's retry budget is spent is read from them.
	Message        string     `json:"message"`
	RuntimeFailure string     `json:"runtime_failure"`
	FailedAt       *time.Time `json:"failed_at"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

// SleepIntent returns the desired sleep level recorded in DesiredStateJSON.
func (in *Instance) SleepIntent() int {
	if in == nil || in.DesiredStateJSON == "" {
		return 0
	}
	var spec struct {
		DesiredSleep int `json:"desired_sleep"`
	}
	if json.Unmarshal([]byte(in.DesiredStateJSON), &spec) != nil {
		return 0
	}
	return spec.DesiredSleep
}

// Asleep reports whether the instance is sleeping or ordered to sleep: the
// rule of planning.InstanceAsleep.
func (in *Instance) Asleep() bool {
	return in != nil && (in.SleepLevel > 0 || in.SleepIntent() > 0)
}

// Node is the gateway's store-free view of a node row.
type Node struct {
	ID            uint   `json:"id"`
	UUID          string `json:"uuid"`
	RuntimeDriver string `json:"runtime_driver"`
}

// Model is the gateway's store-free view of a model row.
type Model struct {
	ID              uint   `json:"id"`
	InputModalities string `json:"input_modalities"`
}

// AIConfig is the gateway's store-free view of an external AI configuration row.
type AIConfig struct {
	ID      uint   `json:"id"`
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
	Model   string `json:"model"`
}

// Change is one announced change. It carries no payload: the gateway reads
// the current state again.
type Change struct {
	Topic  string `json:"topic"`
	Key    string `json:"key"`
	Reason string `json:"reason"`
}

// Snapshot is the rows the gateway builds its route table from, read at one
// moment. It is plain data and survives encoding unchanged.
type Snapshot struct {
	// Generation is one more than the count of instance and deployment
	// changes announced before the rows were read: a candidate built from
	// the rows is exactly what a read returns while that count stands.
	Generation  uint64       `json:"generation"`
	Deployments []Deployment `json:"deployments"`
	Instances   []Instance   `json:"instances"`
	// NodeUUID and NodeDriver are each node's UUID and runtime driver, by
	// node id.
	NodeUUID   map[uint]string `json:"node_uuid"`
	NodeDriver map[uint]string `json:"node_driver"`
}

// Snapshots supplies the routing rows and says when they changed.
type Snapshots interface {
	// Snapshot reads the routing rows now.
	Snapshot() (*Snapshot, error)
	// Changes delivers the changes of the given topics until stop is called.
	Changes(buffer int, topics ...string) (changes <-chan Change, stop func())
	// Generation counts the changes announced on a topic.
	Generation(topic string) uint64
	// Announces reports whether changes are announced at all; without it
	// Generation stands at zero and proves nothing.
	Announces() bool
}

// Lookups are the reads a request makes outside the route table: the key it
// presents, and the rows of a name the table could not route.
type Lookups interface {
	// ResolveAPIKey is ErrInvalidAPIKey for a refused credential (also
	// ErrUserDisabled / ErrTenantDisabled when its account/tenant is disabled)
	// and another error when the key could not be checked.
	ResolveAPIKey(presented string) (APIKeyIdentity, error)
	APIKeyScopeByID(id uint) (APIKeyIdentity, error)
	InferenceOpenAccess() (bool, error)
	PriorityClassGeneration() uint64
	PriorityClassTable() (priority.Table, error)

	DeploymentsByServedName(tenant TenantID, name string) ([]Deployment, error)
	GetDeployment(id uint) (*Deployment, error)
	InstancesForDeployment(deploymentID uint) ([]Instance, error)
	InstanceByUUID(uuid string) (*Instance, error)
	NodeByID(id uint) (*Node, error)
	GetModel(id uint) (*Model, error)
	TemplateSpecAPIContracts(keys []TemplateSpecKey) (map[TemplateSpecKey]string, error)
}

// Reports are what the gateway writes back while it serves.
type Reports interface {
	// SetNodeServingForward records how the gateway last reached a node
	// over its serving network.
	SetNodeServingForward(nodeUUID string, status ServingForwardStatus) error
}

// ControlPlane are the calls that need the control plane itself and have no
// place in a snapshot: the Playground's contract of a deployment's model and
// its external model configurations with their keys.
type ControlPlane interface {
	DeploymentContract(deployment *Deployment) inferenceapi.Contract
	ListAIConfigs() ([]AIConfig, error)
	DecryptAIKey(box *auth.Secretbox, sealed string) (string, error)
}

// Source is everything the gateway is given.
type Source interface {
	Snapshots
	Lookups
	Reports
	ControlPlane
}
