package planning

import (
	"context"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/modelcache"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Narrow store read/write contracts for planning, grouped by theme.
// *store.Store satisfies every interface below without modification so
// production callers pass it unchanged while tests can supply tiny fakes.

// --- Weights, images, and peer sync ---

// PullSourceRulesReader reads configured pull source rules.
type PullSourceRulesReader interface {
	PullSourceRules() ([]store.PullSourceRuleSpec, error)
}

// SourceAuthReader reads stored model/image source credentials.
type SourceAuthReader interface {
	SourceAuths() ([]proto.SourceAuth, error)
}

// ImagePullPlanReader is the narrow store read surface ImagePullPlanFor needs.
type ImagePullPlanReader interface {
	PullSettingsReader
	ImageRefReader
	ImageNode(imageID, nodeID uint) (*store.ImageNode, error)
	ImageCopies(ref string, templateSources []string) []string
}

// SyncPeersReader is the narrow store read surface SyncPeersFor needs.
type SyncPeersReader interface {
	NodeFactsReader
	SyncGroups() ([]store.SyncGroupSpec, error)
}

// --- Catalog facts ---

// CatalogKVReader reads catalog KV-per-token facts for a model.
type CatalogKVReader interface {
	InferenceModelByID(id uint) (*store.InferenceModel, error)
	InferenceModelByModelID(modelID string) (*store.InferenceModel, error)
	WeightRepoIndex(build func([]store.InferenceSpecWeightSources) map[string]uint) (map[string]uint, error)
}

type catalogSelectionKVReader interface {
	CatalogKVReader
	InferenceModelKVBytesPerTokenByID(id uint) (modelID, kvBytesPerToken string, err error)
}

// --- Storage and disk admission ---

// StorageNodesReader reads which nodes can serve a storage.
type StorageNodesReader interface {
	ReadyStorageNodes(storageID uint, writable bool) ([]uint, error)
	NodeByID(id uint) (*store.Node, error)
}

// CachePlanReader reads per-node cache entries and the storage reserve policy.
type CachePlanReader interface {
	NodeCacheEntries(storageID, nodeID uint) ([]modelcache.Entry, error)
	StoragePolicy() store.StoragePolicy
}

type modelFileAtReader interface {
	ModelFileAt(ref store.FileRef) (*store.ModelFile, error)
}

type storageAdmissionReader interface {
	CachePlanReader
	modelFileAtReader
	ModelSourceOn(modelID uint, node *store.Node, rules store.SourceRules) (store.ModelSource, error)
	EffectiveStorageForNode(storage *store.Storage, node *store.Node) (store.EffectiveStorage, bool, error)
}

// --- Ledger, cards, fleet occupancy, and quota room ---

// DeploymentInstancesReader reads all instances belonging to one deployment.
type DeploymentInstancesReader interface {
	InstancesForDeployment(depID uint) ([]store.Instance, error)
}

// ResidueReader reads deployment and model rows needed to estimate sleeper residue.
type ResidueReader interface {
	GetDeployment(id uint) (*store.Deployment, error)
	GetModel(id uint) (*store.Model, error)
}

// GPUAllocationsReader reads the facts needed to derive one node's GPU ledger.
type GPUAllocationsReader interface {
	ResidueReader
	DeploymentInstancesReader
	InstancesForNode(nodeID uint) ([]store.Instance, error)
}

// NodeSnapshotReader reads the facts needed to build a scheduler node snapshot.
type NodeSnapshotReader interface {
	GPUAllocationsReader
	DeploymentPolicy() store.DeploymentPolicy
	NodeTopologyJSON(nodeID uint) string
}

// FleetAllocationsReader reads the facts needed to derive per-GPU allocations
// across a fleet from preloaded instances and deployments.
type FleetAllocationsReader interface {
	ResidueReader
	LedgerModels(ids []uint) ([]store.Model, error)
}

// FleetCardsReader reads the facts needed to build a fleet-wide card ledger.
type FleetCardsReader interface {
	FleetAllocationsReader
	LiveInstances() ([]store.Instance, error)
	LedgerDeployments() ([]store.Deployment, error)
}

// SharingDeploymentsReader reads deployments that share cards by yield policy.
type SharingDeploymentsReader interface {
	SharingDeployments() ([]store.Deployment, error)
}

// HeldGPUsReader reads awake and sleeping card holders across the fleet.
type HeldGPUsReader interface {
	SharingDeploymentsReader
	AwakeGPUHolders() (map[uint]map[int]bool, error)
	SleepingGPUHolders() ([]store.Instance, error)
}

// QuotaRoomReader reads the facts needed to verify an in-place dGPU quota change.
type QuotaRoomReader interface {
	GPUAllocationsReader
	NodeByID(id uint) (*store.Node, error)
	DeploymentPolicy() store.DeploymentPolicy
}

// --- Sleep, wake, and lifecycle ---

// SleepLevelReader reads model weights and node metadata to resolve an L1/L2 sleep level.
type SleepLevelReader interface {
	GetModel(id uint) (*store.Model, error)
	NodeByID(id uint) (*store.Node, error)
}

// SleepOrderStore is the store surface OrderSleep needs to validate and write a sleep order.
type SleepOrderStore interface {
	SleepLevelReader
	DeploymentInstancesReader
	wakeOrderReads
	eventWrites
	WriteSleepOrder(dep *store.Deployment, uuids []string, level int, mode string, held bool, rec store.EventRecord) error
}

// YieldSleepStore is the store surface OrderYieldGroup and YieldForWake need
// to validate and atomically write a group of holder sleep orders.
type YieldSleepStore interface {
	SleepLevelReader
	DeploymentInstancesReader
	wakeOrderReads
	eventWrites
	OrderYieldSleeps(orders []store.YieldSleep) (int, error)
}

// WakeAdmissionReader reads the facts needed to admit waking sleepers onto their cards.
type WakeAdmissionReader interface {
	GPUAllocationsReader
	NodeByID(id uint) (*store.Node, error)
}

// DeploymentMatchReader reads node UUIDs for matching instances to deployment units.
type DeploymentMatchReader interface {
	NodeByID(id uint) (*store.Node, error)
}

// OrderWakeStore is the store surface OrderWake needs to admit and record a wake order.
type OrderWakeStore interface {
	WakeAdmissionReader
	OrderWake(dep *store.Deployment, uuids []string, whole bool, rec store.WakeRecord) error
}

// YieldTargetsReader reads occupancy, deployments, and wake orders for yielding wakes.
type YieldTargetsReader interface {
	GPUAllocationsReader
	NodeByID(id uint) (*store.Node, error)
	wakeOrderReads
}

// --- Launch evaluation and planning ---

type launchYieldReader interface {
	NodeSnapshotReader
	SharingDeploymentsReader
}

type launchHeldReader interface {
	launchYieldReader
	DeploymentNames(ids []uint) (map[uint]store.DeploymentName, error)
}

// EvaluateReader is the narrow store read surface Input.Evaluate needs.
type EvaluateReader interface {
	launchHeldReader
	storageAdmissionReader
}

// LaunchPlanReader is the narrow store read surface PlanLaunch, PlanTemplateLaunch,
// EverFits, and UnitTrial need.
type LaunchPlanReader interface {
	EvaluateReader
	ImagePullPlanReader
	catalogSelectionKVReader
	ContainerResourcePolicy() store.ContainerResourcePolicy
}

// --- Multi-node suggestions and replica scaling ---

// UnitSuggestReader reads the facts needed to suggest unit placement over a node slice.
type UnitSuggestReader interface {
	HeldGPUsReader
	NodeFactsReader
	ImageFloorReads
	DeploymentInstancesReader
	ModelFilesForModel(modelID uint) ([]store.ModelFile, error)
}

// UnitSuggestListReader reads live nodes plus UnitSuggestReader.
type UnitSuggestListReader interface {
	UnitSuggestReader
	ListNodes() ([]store.Node, error)
}

// UnitSuggestSnapshotReader reads cached fleet nodes plus UnitSuggestReader.
type UnitSuggestSnapshotReader interface {
	UnitSuggestReader
	FleetNodes() ([]store.Node, error)
}

// ScalingStore is the store surface Scaling needs to plan and persist replica/PD changes.
type ScalingStore interface {
	UnitSuggestListReader
	GetDeployment(id uint) (*store.Deployment, error)
	DeploymentRequirements(id uint) (nodelabel.Requirements, error)
	NodeByID(id uint) (*store.Node, error)
	NodeByUUID(uuid string) (*store.Node, error)
	NodeWithGPUs(uuid string) (*store.Node, error)
	InstanceByUUID(uuid string) (*store.Instance, error)
	TenantRefusal(id store.TenantID) error
	ScaleDeploymentReplicas(id uint, from, replicas int, drain []string) error
	ScheduleDeploymentReplicas(ctx context.Context, id uint, from, replicas int) error
	SetDeploymentReplicaUnits(id uint, patch store.ReplicaUnitsPatch) error
	ScheduleDeploymentReplicaUnits(ctx context.Context, id uint, patch store.ReplicaUnitsPatch, events ...store.EventRecord) error
	SetDeploymentPlacement(id uint, from, placement, nodeIDs string, nodeID uint) error
	ScheduleDeploymentPlacement(ctx context.Context, id uint, from, placement, nodeIDs string, nodeID uint, events ...store.EventRecord) error
}
