package deployment

import (
	"context"
	"errors"
	"math"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Why a live instance keeps its memory limit until it is restarted
// (dto.DGPUQuotaPending.Reason).
const (
	quotaPendingBackend = "backend"  // its partition backend reads the limit only at start
	quotaPendingAsleep  = "asleep"   // a lower limit could fail its wake
	quotaPendingStart   = "starting" // a lower limit could fail its start
	quotaPendingInUse   = "in_use"   // it holds more than the lower limit
	quotaPendingUnknown = "no_usage" // what it holds is not known, so a lower limit is not risked
)

// dgpuMemoryWindow is how old a report of what an instance holds may be to
// be trusted when its limit goes down.
const dgpuMemoryWindow = 2 * time.Minute

// DGPUQuotaReader reads a deployment, its instances and its node
// requirements in the caller's tenant; *store.TenantStore is one.
type DGPUQuotaReader interface {
	Deployment(id uint) (*store.Deployment, error)
	InstancesForDeployment(depID uint) ([]store.Instance, error)
	DeploymentRequirements(id uint) (nodelabel.Requirements, error)
}

// DGPUQuotaStore reads the GPU ledger a new limit is checked against, which
// every tenant's instances share, and writes the limit and its event;
// *store.Store is one. It does not check the tenant: a deployment reaches it
// only after the DGPUQuotaReader found it.
type DGPUQuotaStore interface {
	planning.QuotaRoomReader
	SetDeploymentDGPUQuota(id uint, vramLimitBytes int64, live []string) error
	AddDeploymentEventCode(tenant store.TenantID, deploymentID uint, kind, code string, params map[string]any)
}

// DGPUMemoryPoint is what a dGPU instance held on one of its cards at its
// last report: the partition backend's own count, which is what it compares
// a limit against.
type DGPUMemoryPoint struct {
	InstanceUUID string
	Bytes        int64
}

// DGPUMemory is the last report of each dGPU instance on each of its cards,
// none older than sinceMS (Unix milliseconds).
type DGPUMemory func(sinceMS int64) ([]DGPUMemoryPoint, error)

// EverFits refuses, with a ProductError, a stored deployment no node could
// run; Service.CheckStoredCanEverFit is one.
type EverFits func(ctx context.Context, dep *store.Deployment, reqs map[string][]string) error

// DGPUQuotas is the use case of changing the dGPU memory limit of a
// single-node dGPU deployment, in effect at once. The deployment's next
// instances start under the new limit, and each running instance is held to
// it in place where that is safe: the store rewrites the limit its desired
// state carries (which the GPU ledger charges) and the agent rewrites the
// limit the partition backend enforces. An engine that sizes its pool once
// at start, as vLLM does, only uses a new limit after a restart, which stays
// the operator's call; one that allocates as it goes uses it straight away.
//
// An instance is left at its limit until its next restart when its backend
// reads the limit only at start, or when the limit goes down and the
// instance holds more than it, is starting or asleep, or reports nothing:
// a lower limit under what an engine holds fails its next allocation, which
// ends the engine.
//
// Refused outright: a limit no node could run the deployment under, and a
// card that could not keep the instances being raised at the new limit.
type DGPUQuotas struct {
	read     DGPUQuotaReader
	store    DGPUQuotaStore
	memory   DGPUMemory
	everFits EverFits
}

// NewDGPUQuotas is the quota use case over a tenant's reads, the store's
// ledger and writes, the reported dGPU memory and the check that a limit can
// be run under at all.
func NewDGPUQuotas(read DGPUQuotaReader, st DGPUQuotaStore, memory DGPUMemory, everFits EverFits) *DGPUQuotas {
	return &DGPUQuotas{read: read, store: st, memory: memory, everFits: everFits}
}

// DeploymentDGPUQuota is the quota of one deployment that was found.
type DeploymentDGPUQuota struct {
	q   *DGPUQuotas
	dep *store.Deployment
}

// Of finds the deployment whose quota is changed, so a caller can answer
// that it does not exist before it reads the change. Any failure to read it
// is KindNotFound.
func (q *DGPUQuotas) Of(deploymentID uint) (*DeploymentDGPUQuota, error) {
	dep, err := q.read.Deployment(deploymentID)
	if err != nil {
		return nil, notFound(err)
	}
	return &DeploymentDGPUQuota{q: q, dep: dep}, nil
}

// DGPUQuotaChange is a change's answer: the deployment under its new limit,
// the instances held to it in place (by UUID) and the ones that keep their
// own until their next restart. Neither list is nil.
type DGPUQuotaChange struct {
	Deployment *store.Deployment
	Live       []string
	Pending    []dto.DGPUQuotaPending
}

// Change validates req, writes the new limit and records it on the
// deployment's timeline. A limit the deployment and every instance that
// could take it already have writes nothing.
func (d *DeploymentDGPUQuota) Change(ctx context.Context, req dto.DeploymentDGPUQuotaRequest) (*DGPUQuotaChange, error) {
	dep := d.dep
	limit, err := quotaLimit(dep, req)
	if err != nil {
		return nil, err
	}
	insts, err := d.q.read.InstancesForDeployment(dep.ID)
	if err != nil {
		return nil, internal(err)
	}
	live, pending, err := d.q.outcomes(insts, limit)
	if err != nil {
		return nil, internal(err)
	}
	if limit == dep.VRAMLimitBytes && len(live) == 0 {
		return &DGPUQuotaChange{Deployment: dep, Live: live, Pending: pending}, nil
	}
	if err := d.checkRoom(ctx, limit, live); err != nil {
		return nil, err
	}
	if err := d.q.store.SetDeploymentDGPUQuota(dep.ID, limit, live); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, notFound(err) // deleted while the request was read
		}
		return nil, internal(err)
	}
	d.q.store.AddDeploymentEventCode(dep.TenantID, dep.ID, store.EventKindSchedule, store.EventDeploymentDGPUQuotaChanged, map[string]any{
		"from_bytes": dep.VRAMLimitBytes, "to_bytes": limit, "live": len(live), "pending": len(pending),
	})
	updated, err := d.q.read.Deployment(dep.ID)
	if err != nil {
		return nil, internal(err)
	}
	return &DGPUQuotaChange{Deployment: updated, Live: live, Pending: pending}, nil
}

// quotaLimit is the limit in bytes req asks for, refused when dep has no
// quota to change in place or the limit is not one a slice can have.
func quotaLimit(dep *store.Deployment, req dto.DeploymentDGPUQuotaRequest) (int64, error) {
	if dep.State == store.DeployDeleting {
		return 0, conflict(productError(messages.ErrorDeploymentDeleting, "the deployment is being deleted", nil))
	}
	if dep.VRAMLimitBytes <= 0 {
		return 0, invalid(productError(messages.ErrorDGPUQuotaNotPartitioned, "the deployment runs on whole cards; it has no dGPU quota", nil))
	}
	pd, err := planning.PDOf(dep.Placement)
	if err != nil {
		return 0, internal(err)
	}
	if pd != nil || dep.NNodes > 1 {
		shape := "multi_node"
		if pd != nil {
			shape = "pd"
		}
		return 0, invalid(productError(messages.ErrorDGPUQuotaNotEditable, "a multi-node or PD deployment places its ranks one by one; its quota is not changed in place", map[string]any{"shape": shape}))
	}
	if math.IsNaN(req.VRAMLimitGiB) || req.VRAMLimitGiB <= 0 || req.VRAMLimitGiB > 1<<20 {
		return 0, invalid(productError(messages.ErrorDGPUQuotaInvalid, "vram_limit_gib must be a positive number of GiB", map[string]any{"field": "vram_limit_gib", "value": req.VRAMLimitGiB}))
	}
	return int64(req.VRAMLimitGiB * (1 << 30)), nil
}

// checkRoom refuses a limit no node could run the deployment under, and one
// a card cannot keep the live instances at.
func (d *DeploymentDGPUQuota) checkRoom(ctx context.Context, limit int64, live []string) error {
	reqs, err := d.q.read.DeploymentRequirements(d.dep.ID)
	if err != nil {
		return internal(err)
	}
	next := *d.dep
	next.VRAMLimitBytes = limit
	if err := d.q.everFits(ctx, &next, reqs); err != nil {
		var refused *messages.ProductError
		if errors.As(err, &refused) {
			return invalid(err)
		}
		return internal(err)
	}
	short, err := planning.QuotaRoom(d.q.store, d.dep, limit, live)
	if err != nil {
		return internal(err)
	}
	if short != nil {
		return conflict(productError(messages.ErrorDGPUQuotaNoRoom, "a card the replicas hold cannot keep them at the new quota", map[string]any{
			"node": nodeDisplayName(short.Node), "gpu": short.GPUIndex, "free_gib": gib1(short.FreeBytes), "need_gib": gib1(short.NeedBytes),
		}))
	}
	return nil
}

// outcomes sorts a deployment's live instances into those held to limit in
// place and those that keep their own until their next restart.
func (q *DGPUQuotas) outcomes(insts []store.Instance, limit int64) ([]string, []dto.DGPUQuotaPending, error) {
	var used map[string]int64
	live := []string{}
	pending := []dto.DGPUQuotaPending{}
	for i := range insts {
		inst := &insts[i]
		switch inst.State {
		case proto.InstStopped, proto.InstFailed, proto.InstPendingRemoval, proto.InstRemoving:
			continue // replaced or gone; its successor starts under the deployment's limit
		}
		spec, err := inst.DesiredState()
		if err != nil || spec.VRAMLimitBytes <= 0 {
			continue
		}
		backendID := spec.PartitionBackend
		if backendID == "" {
			backendID = accelerator.BackendNVIDIALogical
		}
		backend, ok := accelerator.Lookup(backendID)
		if !ok || !accelerator.LiveMemoryLimit(backend) {
			pending = append(pending, dto.DGPUQuotaPending{InstanceUUID: inst.UUID, Reason: quotaPendingBackend})
			continue
		}
		if limit >= spec.VRAMLimitBytes {
			if limit != spec.VRAMLimitBytes {
				live = append(live, inst.UUID)
			}
			continue
		}
		switch {
		case planning.InstanceSleepIntent(inst) > 0 || planning.ReportedSleepLevel(q.store, inst) > 0:
			pending = append(pending, dto.DGPUQuotaPending{InstanceUUID: inst.UUID, Reason: quotaPendingAsleep})
			continue
		case inst.State != proto.InstRunning:
			pending = append(pending, dto.DGPUQuotaPending{InstanceUUID: inst.UUID, Reason: quotaPendingStart})
			continue
		}
		if used == nil {
			if used, err = q.held(); err != nil {
				return nil, nil, err
			}
		}
		held, known := used[inst.UUID]
		switch {
		case !known:
			pending = append(pending, dto.DGPUQuotaPending{InstanceUUID: inst.UUID, Reason: quotaPendingUnknown})
		case held > limit:
			pending = append(pending, dto.DGPUQuotaPending{InstanceUUID: inst.UUID, Reason: quotaPendingInUse, UsedBytes: held})
		default:
			live = append(live, inst.UUID)
		}
	}
	return live, pending, nil
}

// held is what each dGPU instance held on its fullest card at its last
// report. An instance that has not reported lately is absent.
func (q *DGPUQuotas) held() (map[string]int64, error) {
	points, err := q.memory(time.Now().UTC().Add(-dgpuMemoryWindow).UnixMilli())
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, point := range points {
		if point.InstanceUUID == "" {
			continue
		}
		if held, seen := out[point.InstanceUUID]; !seen || point.Bytes > held {
			out[point.InstanceUUID] = point.Bytes
		}
	}
	return out, nil
}

// gib1 is bytes as GiB to one decimal, the precision a refusal names.
func gib1(bytes int64) float64 { return math.Round(float64(bytes)/(1<<30)*10) / 10 }
