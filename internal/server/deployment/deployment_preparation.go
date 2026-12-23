package deployment

import (
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ModelPreparation is model preparation where it is produced: the in-memory
// facts (prepobs) — the agents' copy frames in the hub, the nodes the
// controller chose and the cache evictions it runs. It only reads: the retry
// of a failed cache copy, which calls nodes, is one of the operator's model
// transfers (api.ModelTransfers), so a list that is handed preparation whole
// reaches no call to an agent (ADR 0126 decision 3). Nil shows every
// unfinished model as waiting for an update.
type ModelPreparation interface {
	ModelCopyObservation(file *store.ModelFile) (proto.ModelFileStatus, bool)
	// ModelFetchRetry is the retry a download is waiting on (prepobs.Retries).
	ModelFetchRetry(file *store.ModelFile) (proto.ModelFetchRetry, bool)
	CachePhase(ref store.FileRef) string
	PreparationNodes(dep *store.Deployment) []uint
	// PreparationGeneration counts the changes of what PreparationNodes
	// answers. The choice is in memory and no change of it is announced, so
	// a snapshot that keeps states across reads (Lists) compares it.
	PreparationGeneration() uint64
}

// PreparationReads is how both lookups read those observations.
type PreparationReads struct{ prep ModelPreparation }

// NewPreparationReads reads the observations prep holds; nil holds none.
func NewPreparationReads(prep ModelPreparation) PreparationReads { return PreparationReads{prep} }

func (r PreparationReads) ModelCopyObservation(file *store.ModelFile) (proto.ModelFileStatus, bool) {
	if r.prep == nil {
		return proto.ModelFileStatus{}, false
	}
	return r.prep.ModelCopyObservation(file)
}

// FetchRetry is the retry a download is waiting on, as the API shows it.
func (r PreparationReads) FetchRetry(file *store.ModelFile) *dto.ModelFetchRetry {
	if r.prep == nil {
		return nil
	}
	retry, ok := r.prep.ModelFetchRetry(file)
	if !ok {
		return nil
	}
	return &dto.ModelFetchRetry{Attempt: retry.Attempt, Attempts: retry.Attempts, WaitSeconds: retry.WaitSeconds, Throttled: retry.Throttled, Cause: retry.Cause, File: retry.File, Listing: retry.Listing}
}

func (r PreparationReads) CachePhase(ref store.FileRef) string {
	if r.prep == nil {
		return ""
	}
	return r.prep.CachePhase(ref)
}

// preparationNodeIDs are the nodes a deployment's weights are being prepared
// on: those its live instances run on plus those the controller chose for
// instances to come, else the nodes it is pinned to.
func (r PreparationReads) preparationNodeIDs(dep *store.Deployment, instances []store.Instance) []uint {
	var ids []uint
	if r.prep != nil {
		ids = r.prep.PreparationNodes(dep)
	}
	for _, inst := range instances {
		if inst.State != proto.InstStopped && inst.State != proto.InstFailed {
			ids = append(ids, inst.NodeID)
		}
	}
	if len(ids) == 0 {
		ids = dep.NodeIDList()
	}
	seen := map[uint]bool{}
	out := make([]uint, 0, len(ids))
	for _, id := range ids {
		if id != 0 && !seen[id] {
			out = append(out, id)
			seen[id] = true
		}
	}
	return out
}

// ModelProgress is where every model the deployment reads stands on
// every node it is being prepared on. shown includes a model that has no row
// on a node yet, so its waiting reason (an eviction, an offline node) is
// visible; recorded holds only rows that exist, which is what the runtime
// state reads — a row that does not exist says nothing about the deployment.
func ModelProgress(rows Rows, dep *store.Deployment) (shown, recorded []dto.ModelNodePresence) {
	// A node reads only its rank's models when the weights are rank-scoped.
	nodeModels, err := planning.NodeModelIDs(dep)
	if err != nil {
		return nil, nil
	}
	rules := store.SourceRules{Pinned: store.StoragePins(rows.Requirements(dep.ID)), SaveTo: dep.SaveToStorageID, Deployment: dep.ID}
	for _, nodeID := range rows.PreparationNodes(dep) {
		node := rows.Node(nodeID)
		if node == nil {
			continue
		}
		for _, modelID := range nodeModels(node) {
			presence, exists := modelPreparationPresence(rows, node, modelID, rules)
			shown = append(shown, presence)
			if exists {
				recorded = append(recorded, presence)
			}
		}
	}
	return shown, recorded
}

// RecordedModelProgress is deploymentModelProgress's recorded half.
func RecordedModelProgress(rows Rows, dep *store.Deployment) []dto.ModelNodePresence {
	_, recorded := ModelProgress(rows, dep)
	return recorded
}

func modelPreparationPresence(rows Rows, node *store.Node, modelID uint, rules store.SourceRules) (dto.ModelNodePresence, bool) {
	source := rows.ModelSource(modelID, node, rules)
	storage := source.Location.Storage
	file := planning.ModelPreparationFile(source)
	exists := file != nil
	if !exists {
		file = &store.ModelFile{ModelID: modelID, NodeID: node.ID, StorageID: storage.ID, State: proto.MFPending}
	}
	presence := ModelNodePresence(file, node)
	presence.ModelID = modelID
	if model := rows.Model(modelID); model != nil {
		presence.ModelName = model.DisplayName()
	}
	presence.StorageID, presence.StorageName, presence.StorageType = storage.ID, storage.Name, storage.Type
	presence.Cache = storage.Type == proto.StorageNFSCache
	if source.Location.HostPath != "" {
		presence.Path = source.Location.HostPath
	}
	if from := rows.Node(file.TransferSourceNodeID); from != nil {
		presence.SourceNodeUUID, presence.SourceNodeName = from.UUID, nodeDisplayName(from)
	}
	var observation *proto.ModelFileStatus
	if observed, ok := rows.ModelCopyObservation(file); ok {
		observation = &observed
	}
	view := planning.PrepareModelView(node, source, observation, rows.CachePhase(store.FileRef{ModelID: modelID, NodeID: node.ID, StorageID: storage.ID}))
	if exists {
		presence.Retry = rows.FetchRetry(file)
	}
	presence.Preparation = &dto.ModelPreparation{Phase: view.Phase, Reason: view.Reason, TotalKnown: view.TotalKnown, IdleSeconds: view.IdleSeconds, ETASeconds: view.ETASeconds, Retryable: view.Retryable}
	if view.Observed {
		presence.Downloaded, presence.SizeBytes, presence.TransferredBytes = observation.BytesDone, observation.BytesTotal, observation.TransferBytesDone
		presence.RateBps = observation.RateBytesPerS
		presence.Progress = TransferProgress(observation.BytesDone, observation.BytesTotal)
	}
	if !view.RateShown {
		presence.RateBps = 0
	}
	return presence, exists
}

func (l StoreRows) PreparationNodes(dep *store.Deployment) []uint {
	return l.preparationNodeIDs(dep, l.Instances(dep.ID))
}

// PreparationNodeUUIDs is PreparationNodes of the deployment by its id, for
// a reader outside the deployment views; none for one that is gone.
func (l StoreRows) PreparationNodeUUIDs(id uint) []string {
	dep := l.Deployment(id)
	if dep == nil {
		return nil
	}
	var out []string
	for _, nodeID := range l.PreparationNodes(dep) {
		if node := l.Node(nodeID); node != nil {
			out = append(out, node.UUID)
		}
	}
	return out
}

func (l *ListRows) PreparationNodes(dep *store.Deployment) []uint {
	return l.preparationNodeIDs(dep, l.Instances(dep.ID))
}

func (l StoreRows) ModelSource(id uint, node *store.Node, rules store.SourceRules) store.ModelSource {
	source, _ := l.st.ModelSourceOn(id, node, rules)
	return source
}

func (l *ListRows) ModelSource(id uint, node *store.Node, rules store.SourceRules) store.ModelSource {
	if l.fresh != nil {
		return l.fresh.sources.Source(id, node.ID, rules)
	}
	return l.sources.Source(id, node.ID, rules)
}

func (l *ListRows) loadPreparationSources(deployments []store.Deployment, files []store.ModelFile, everyNode bool) error {
	nodeIDs := map[uint]bool{}
	if everyNode {
		for id := range l.nodes {
			nodeIDs[id] = true
		}
	}
	for i := range deployments {
		for _, id := range l.PreparationNodes(&deployments[i]) {
			nodeIDs[id] = true
		}
	}
	nodes := make([]*store.Node, 0, len(nodeIDs))
	for id := range nodeIDs {
		if node := l.nodes[id]; node != nil {
			nodes = append(nodes, node)
		}
	}
	var err error
	l.sources, err = l.st.ModelSourcesFrom(nodes, files, l.storageRows)
	return err
}
