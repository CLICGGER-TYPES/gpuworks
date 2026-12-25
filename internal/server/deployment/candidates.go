package deployment

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// CandidateReader reads a deployment, its instances and its node
// requirements in the caller's tenant; *store.TenantStore is one.
type CandidateReader interface {
	Deployment(id uint) (*store.Deployment, error)
	InstancesForDeployment(depID uint) ([]store.Instance, error)
	DeploymentRequirements(id uint) (nodelabel.Requirements, error)
}

// CandidateStore reads what is not one tenant's: the nodes and what matching
// them against requirements needs, the GPUs held on them, where the model
// is, the model and the image's catalog row, each in bulk; *store.Store is
// one.
type CandidateStore interface {
	planning.HeldGPUsReader
	planning.NodeFactsReader
	planning.ImageFloorReads
	FleetNodes() ([]store.Node, error)
	ModelFilesForModel(modelID uint) ([]store.ModelFile, error)
	GetModel(id uint) (*store.Model, error)
}

// CandidateDeps is what the candidates of a deployment are read through.
type CandidateDeps struct {
	Read  CandidateReader
	Store CandidateStore
	// Online reports whether a node's agent is connected; nil reads the
	// nodes' stored state.
	Online func(uuid string) bool
	// Resolve resolves the networks of nodes (network.Service.Resolve).
	Resolve func([]store.Node) (netplan.Resolution, error)
}

// Candidates is the use case of showing why a deployment's replicas land
// where they do, or nowhere: the cluster classified for its next replica
// exactly as the controller classifies it (planning.BuildPool), read live
// from the same bulk reads, a page at a time. It plans nothing and writes
// nothing: whether a candidate that looks like it has room really has is the
// controller's trial.
type Candidates struct{ d CandidateDeps }

// NewCandidates is the candidates use case over d.
func NewCandidates(d CandidateDeps) *Candidates { return &Candidates{d: d} }

// CandidatePool is the pool of one deployment that was found.
type CandidatePool struct {
	c   *Candidates
	dep *store.Deployment
}

// Of finds the deployment, so a caller can answer that it does not exist
// before it reads which page is wanted. Only a deployment that does not
// exist is KindNotFound; one that cannot be read is KindInternal.
func (c *Candidates) Of(deploymentID uint) (*CandidatePool, error) {
	dep, err := c.d.Read.Deployment(deploymentID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, notFound(err)
	}
	if err != nil {
		return nil, internal(err)
	}
	return &CandidatePool{c: c, dep: dep}, nil
}

// CandidateQuery is the page of a pool that is wanted: at most Limit entries
// after the first Offset, of those with Status, or of all when it is empty.
type CandidateQuery struct {
	Offset, Limit int
	Status        planning.PoolStatus
}

// CandidatePage is one page of a deployment's pool.
type CandidatePage struct {
	// Nodes is how many nodes the cluster has.
	Nodes int
	// Counts is how many nodes have each status, every status present: they
	// cover the whole cluster and add up to Nodes.
	Counts map[planning.PoolStatus]int
	// UnmetByKey counts the unmet nodes by the requirement they fail first.
	UnmetByKey map[string]int
	Strategy   store.PlacementStrategy
	// Total is how many entries the query matches, on every page.
	Total int
	// Entries is the page, in the order replicas try nodes.
	Entries []planning.PoolEntry
}

// Page builds the pool and answers the page of it the query asks for. Its
// errors are KindInternal.
func (p *CandidatePool) Page(query CandidateQuery) (*CandidatePage, error) {
	pool, nodes, err := p.build()
	if err != nil {
		return nil, internal(err)
	}
	page := &CandidatePage{Nodes: nodes, Counts: map[planning.PoolStatus]int{}, UnmetByKey: pool.UnmetByKey, Strategy: p.dep.PlacementStrategy}
	for _, status := range planning.PoolStatuses() {
		page.Counts[status] = pool.Counts[status]
	}
	for _, entry := range pool.Entries {
		if query.Status != "" && entry.Status != query.Status {
			continue
		}
		page.Total++
		if page.Total <= query.Offset || len(page.Entries) == query.Limit {
			continue
		}
		page.Entries = append(page.Entries, entry)
	}
	return page, nil
}

// build builds the deployment's pool from the reads the controller makes:
// nodes, held GPUs, the model's files, its own instances, and the networks
// when a requirement names one. It also answers how many nodes it judged.
func (p *CandidatePool) build() (*planning.Pool, int, error) {
	d, dep := p.c.d, p.dep
	nodes, err := d.Store.FleetNodes()
	if err != nil {
		return nil, 0, err
	}
	held, err := planning.HeldGPUs(d.Store, dep.YieldPolicy)
	if err != nil {
		return nil, 0, err
	}
	files, err := d.Store.ModelFilesForModel(dep.ModelID)
	if err != nil {
		return nil, 0, err
	}
	instances, err := d.Read.InstancesForDeployment(dep.ID)
	if err != nil {
		return nil, 0, err
	}
	reqs, err := d.Read.DeploymentRequirements(dep.ID)
	if err != nil {
		return nil, 0, err
	}
	facts := planning.LoadNodeFacts(d.Store, d.Resolve, nodes, reqs)
	online := d.Online
	if online == nil {
		online = planning.StoredOnline(nodes)
	}
	placement, err := planning.ParsePlacement(dep.Placement)
	if err != nil {
		return nil, 0, err
	}
	admission := planning.TargetRefusalFor(dep, reqs, func() (*store.Model, error) { return d.Store.GetModel(dep.ModelID) }, online)
	var floorErr error
	pool := planning.BuildPool(planning.PoolFacts{
		Nodes: nodes, Held: held, Files: files, Facts: facts, Instances: instances,
		Online: online, Requirements: reqs, Strategy: dep.PlacementStrategy, Need: planning.ReplicaGPUNeed(dep), Placement: placement,
		TargetRefusal: admission.Refusal,
		DriverFloor: func() *deploy.DriverFloor {
			floor, err := planning.LoadImageDriverFloor(d.Store, dep.Image)
			floorErr = err
			return floor
		},
	})
	// Both are read while the pool is built, and only then known to have
	// failed; a model that cannot be judged is the one reported.
	if err := admission.Err(); err != nil {
		return nil, 0, err
	}
	if floorErr != nil {
		return nil, 0, floorErr
	}
	return pool, len(nodes), nil
}
