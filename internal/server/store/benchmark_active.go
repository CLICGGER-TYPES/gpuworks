package store

import (
	"cmp"
	"context"
	"slices"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/benchqueue"
)

// activeBenchmarkStates are the states of a run admitted and not yet
// finished: it holds its load origin, deployment and node.
var activeBenchmarkStates = []string{"pending", "running"}

// openBenchmarkStates are the states of a run not yet finished, queued ones
// included (ADR 0124).
var openBenchmarkStates = []string{"queued", "pending", "running"}

// BenchmarkRunOpen says whether a run in state is not finished yet: it can
// still be canceled and cannot be deleted.
func BenchmarkRunOpen(state string) bool { return slices.Contains(openBenchmarkStates, state) }

// ActiveBenchmarkRun is what deciding whether a run contends with a run not
// yet finished needs of it.
type ActiveBenchmarkRun struct {
	ID uint
	// TenantID is the run's tenant: the queue is every tenant's runs, but a
	// tenant is told only its own runs' names (ADR 0099 decision 6).
	TenantID     TenantID
	Name         string
	State        string
	LoadOrigin   string
	TargetKind   string
	DeploymentID uint
	InstanceUUID string
	// TargetNodeID is the node hosting the run's managed target leader: the
	// instance the run pinned at creation, or, when that instance is gone or
	// none was pinned, the deployment's newest rank 0 instance. Zero for an
	// external target, a deployment with no such instance left, or a run
	// with no deployment.
	TargetNodeID uint
	CreatedAt    time.Time
}

// QueueRun is the run as the queue rule sees it: only a managed target names
// a deployment.
func (r ActiveBenchmarkRun) QueueRun() benchqueue.Run {
	out := benchqueue.Run{ID: r.ID, Name: r.Name, Queued: r.State == "queued", LoadOrigin: r.LoadOrigin, TargetNodeID: r.TargetNodeID}
	if r.TargetKind == "instance" {
		out.DeploymentID = r.DeploymentID
	}
	return out
}

// ActiveBenchmarkRuns lists the runs not yet finished of every tenant,
// queued ones included, newest first, with the node each one's target runs
// on: the queue the admission loop applies (ADR 0099 decision 6). It reads
// them over the state index and their instances in at most two batched
// reads, so its cost follows the number of open runs, never the history of
// finished ones.
func (s *Store) ActiveBenchmarkRuns() ([]ActiveBenchmarkRun, error) {
	return s.ActiveBenchmarkRunsContext(context.Background())
}

// ActiveBenchmarkRunsContext is ActiveBenchmarkRuns bounded by ctx.
func (s *Store) ActiveBenchmarkRunsContext(ctx context.Context) ([]ActiveBenchmarkRun, error) {
	return openBenchmarkRuns(s.reader().WithContext(ctx))
}

// BenchmarkQueueView is where every queued run stands now and how long a run
// may wait, read once for a whole list (ADR 0124 decision 9): one read of the
// open runs, never of the finished ones. A tenant reads it through its
// handle (TenantStore.BenchmarkQueueView), which names only its own runs.
type BenchmarkQueueView struct {
	queue   *benchqueue.Queue
	MaxWait time.Duration
	// tenantOf is each open run's tenant, and viewer the tenant the view is
	// read for: a blocker of another tenant is not named.
	tenantOf map[uint]TenantID
	viewer   TenantID
}

// benchmarkQueueViewContext reads the queue of every tenant's runs as it stands
// now, for a tenant's handle to name its own.
func (s *Store) benchmarkQueueViewContext(ctx context.Context) (BenchmarkQueueView, error) {
	runs, err := s.ActiveBenchmarkRunsContext(ctx)
	if err != nil {
		return BenchmarkQueueView{}, err
	}
	policy, err := s.BenchmarkQueuePolicyContext(ctx)
	if err != nil {
		return BenchmarkQueueView{}, err
	}
	return BenchmarkQueueView{queue: benchqueue.Evaluate(queueRuns(runs)), MaxWait: policy.MaxWait(), tenantOf: tenantsOf(runs)}, nil
}

// Standing is where run id stands in the queue; false when it is not queued,
// or was not when the view was read. A blocker that is a run of another
// tenant than the view's has RunID 0 and no RunName (ADR 0099 decision 6).
func (v BenchmarkQueueView) Standing(id uint) (benchqueue.Standing, bool) {
	if v.queue == nil {
		return benchqueue.Standing{}, false
	}
	standing, ok := v.queue.Standing(id)
	if ok {
		standing.Blockers = blockersSeenBy(standing.Blockers, v.tenantOf, v.viewer)
	}
	return standing, ok
}

// tenantsOf maps each open run to its tenant.
func tenantsOf(runs []ActiveBenchmarkRun) map[uint]TenantID {
	out := make(map[uint]TenantID, len(runs))
	for _, run := range runs {
		out[run.ID] = run.TenantID
	}
	return out
}

// blockersSeenBy is blockers as tenant viewer is told them: cards, load
// origins and the server's executor are shared, so a run of another tenant
// can hold one of its runs back, but that run's id and name are not the
// viewer's to read (ADR 0099 decision 6). Its kind stays: it says what the
// two runs contend for, which is the viewer's.
func blockersSeenBy(blockers []benchqueue.Blocker, tenantOf map[uint]TenantID, viewer TenantID) []benchqueue.Blocker {
	out := make([]benchqueue.Blocker, len(blockers))
	for i, b := range blockers {
		if tenantOf[b.RunID] != viewer {
			b.RunID, b.RunName = 0, ""
		}
		out[i] = b
	}
	return out
}

func queueRuns(runs []ActiveBenchmarkRun) []benchqueue.Run {
	out := make([]benchqueue.Run, len(runs))
	for i, run := range runs {
		out[i] = run.QueueRun()
	}
	return out
}

// openBenchmarkRuns reads the open runs through db: the reader for a read
// model, the write transaction for a decision.
func openBenchmarkRuns(db *gorm.DB) ([]ActiveBenchmarkRun, error) {
	var rows []BenchmarkRun
	if err := openBenchmarkRunsQuery(db).Find(&rows).Error; err != nil {
		return nil, err
	}
	slices.SortFunc(rows, func(a, b BenchmarkRun) int { return cmp.Compare(b.ID, a.ID) })
	return resolveBenchmarkTargetNodes(db, rows)
}

// openBenchmarkRunsQuery reads the runs not yet finished of every tenant over
// the state index, never the finished history. No ORDER BY: SQLite would
// rather walk the whole table by primary key than sort the few rows the
// index finds; the caller sorts them.
func openBenchmarkRunsQuery(db *gorm.DB) *gorm.DB {
	return acrossTenants(db).db.Model(&BenchmarkRun{}).
		Select("id", "tenant_id", "name", "state", "load_origin", "target_kind", "deployment_id", "instance_uuid", "created_at").
		Where("state IN ?", openBenchmarkStates)
}

// resolveBenchmarkTargetNodes pairs each run with the node its target runs on
// now, in at most two batched reads.
func resolveBenchmarkTargetNodes(db *gorm.DB, rows []BenchmarkRun) ([]ActiveBenchmarkRun, error) {
	out := make([]ActiveBenchmarkRun, len(rows))
	var pinned []string
	for i, run := range rows {
		out[i] = ActiveBenchmarkRun{ID: run.ID, TenantID: run.TenantID, Name: run.Name, State: run.State, LoadOrigin: run.LoadOrigin, TargetKind: run.TargetKind, DeploymentID: run.DeploymentID, InstanceUUID: run.InstanceUUID, CreatedAt: run.CreatedAt}
		if managedBenchmarkTarget(run) && run.InstanceUUID != "" {
			pinned = append(pinned, run.InstanceUUID)
		}
	}
	nodeOfInstance, err := instanceNodes(db, pinned)
	if err != nil {
		return nil, err
	}
	var leaderless []uint
	for i, run := range rows {
		if !managedBenchmarkTarget(run) {
			continue
		}
		if node, ok := nodeOfInstance[run.InstanceUUID]; ok {
			out[i].TargetNodeID = node
			continue
		}
		leaderless = append(leaderless, run.DeploymentID)
	}
	nodeOfLeader, err := deploymentLeaderNodes(db, leaderless)
	if err != nil {
		return nil, err
	}
	for i, run := range rows {
		if out[i].TargetNodeID == 0 && managedBenchmarkTarget(run) {
			out[i].TargetNodeID = nodeOfLeader[run.DeploymentID]
		}
	}
	return out, nil
}

// managedBenchmarkTarget reports whether run measures a deployment of this
// platform, whose instances run on a node.
func managedBenchmarkTarget(run BenchmarkRun) bool {
	return run.TargetKind == "instance" && run.DeploymentID != 0
}

// instanceNodes maps each named instance that still exists to its node.
func instanceNodes(db *gorm.DB, uuids []string) (map[string]uint, error) {
	out := map[string]uint{}
	if len(uuids) == 0 {
		return out, nil
	}
	var rows []Instance
	if err := acrossTenants(db).db.Model(&Instance{}).Select("uuid", "node_id").
		Where("uuid IN ?", slices.Compact(slices.Sorted(slices.Values(uuids)))).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.UUID] = row.NodeID
	}
	return out, nil
}

// deploymentLeaderNodes maps each deployment to the node of its newest rank 0
// instance; a deployment without one is absent.
func deploymentLeaderNodes(db *gorm.DB, ids []uint) (map[uint]uint, error) {
	out := map[uint]uint{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []Instance
	if err := acrossTenants(db).db.Model(&Instance{}).Select("id", "deployment_id", "node_id").
		Where("deployment_id IN ? AND node_rank = 0", slices.Compact(slices.Sorted(slices.Values(ids)))).Find(&rows).Error; err != nil {
		return nil, err
	}
	newest := map[uint]uint{}
	for _, row := range rows {
		if row.ID > newest[row.DeploymentID] {
			newest[row.DeploymentID] = row.ID
			out[row.DeploymentID] = row.NodeID
		}
	}
	return out, nil
}
