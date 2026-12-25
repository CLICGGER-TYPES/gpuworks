package deployment

import (
	"errors"
	"fmt"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// PrioritySchedulingForCommand applies the same final-command guard as launch
// assembly, so evaluation, create and edit agree on the form switch.
func PrioritySchedulingForCommand(engine, vendor string, pd bool, templateArgs, userArgs []string, overrides deploy.ContainerOverrides, entrypoint []string) dto.PrioritySchedulingEligibility {
	refusal := deploy.PrioritySchedulingCommandRefusal(engine, vendor, pd, templateArgs, userArgs, overrides, entrypoint)
	if refusal == nil {
		return dto.PrioritySchedulingEligibility{OK: true}
	}
	return dto.PrioritySchedulingEligibility{Refusal: &messages.Warning{Code: refusal.Code, Params: refusal.Params}, FixArgs: refusal.FixArgs}
}

func requestPriorityScheduling(req *dto.DeployRequest, engine, vendor string, pd bool, templateArgs, userArgs, entrypoint []string) dto.PrioritySchedulingEligibility {
	overrides, _ := RequestContainerOverrides(req.ContainerOverrides) // validated by materialization
	return PrioritySchedulingForCommand(engine, vendor, pd, templateArgs, userArgs, overrides, entrypoint)
}

// ResolvePriorityScheduling is the switch a deployment is stored with: as
// the request says, and on when it says nothing and the launch allows it.
// Asking for it where the launch does not allow it is refused with the
// reason, on the priority_scheduling field.
func ResolvePriorityScheduling(requested *bool, eligibility dto.PrioritySchedulingEligibility) (bool, error) {
	if requested == nil {
		return eligibility.OK, nil
	}
	if *requested && !eligibility.OK && eligibility.Refusal != nil {
		code := eligibility.Refusal.Code
		params := map[string]any{"field": "priority_scheduling"}
		for key, value := range eligibility.Refusal.Params {
			params[key] = value
		}
		return false, productError(code, messages.PrioritySchedulingRefusalFallback(code), params)
	}
	return *requested, nil
}

// requestsPriorityScheduling is the draft's own ask, for previews and
// preflight: the engine adapter still leaves it out where the launch does
// not allow it.
func requestsPriorityScheduling(req *dto.DeployRequest) bool {
	return req.PriorityScheduling == nil || *req.PriorityScheduling
}

// StoredPriorityScheduling is whether a stored deployment runs its engine
// with priority scheduling: what it asked for, as far as its stored launch
// allows it - the launch leaves the switch out where the final command
// does not allow it (deploy.PrioritySchedulingCommandRefusal), so a switch
// stored on such a deployment is not what it runs with. vendor is the
// deployment's target vendor and pd whether it is a PD deployment.
func StoredPriorityScheduling(dep *store.Deployment, vendor string, pd bool) (bool, error) {
	if !dep.PriorityScheduling {
		return false, nil
	}
	refusal, err := storedPriorityRefusal(dep, vendor, pd)
	return refusal == nil, err
}

// storedPriorityRefusal is why a stored deployment's launch leaves priority
// scheduling out, nil when it runs with it.
func storedPriorityRefusal(dep *store.Deployment, vendor string, pd bool) (*deploy.PriorityRefusal, error) {
	snapshot, err := planning.DeploymentTemplate(dep)
	if err != nil {
		return nil, err
	}
	userArgs, err := deploy.ParseArgsText(dep.ExtraArgs)
	if err != nil {
		return nil, err
	}
	overrides := planning.LaunchSourceFromDeployment(dep).Overrides
	return deploy.PrioritySchedulingCommandRefusal(engineNameOf(dep.Engine), vendor, pd, snapshot.ExtraArgs, userArgs, overrides, snapshot.Entrypoint), nil
}

func engineNameOf(name string) string {
	if engine, err := deploy.SelectEngine(name); err == nil {
		return engine.Name()
	}
	return name
}

// PriorityNodeID returns the first assigned node, including rows with only a legacy primary.
func PriorityNodeID(dep *store.Deployment) uint {
	for _, id := range dep.NodeIDList() {
		if id != 0 {
			return id
		}
	}
	return dep.NodeID
}

// PriorityNodeReader resolves stored deployments that predate vendor requirements.
type PriorityNodeReader interface {
	NodeByID(uint) (*store.Node, error)
	NodeByUUID(string) (*store.Node, error)
}

func PriorityVendor(st PriorityNodeReader, dep *store.Deployment, reqs nodelabel.Requirements) (string, error) {
	if v := planning.RequirementVendor(reqs); v != "" {
		return v, nil
	}
	var node *store.Node
	var err error
	if uuid, pinned := planning.PinnedNode(reqs); pinned && dep.NNodes <= 1 {
		node, err = st.NodeByUUID(uuid)
	} else if id := PriorityNodeID(dep); id != 0 {
		node, err = st.NodeByID(id)
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	return planning.RequirementVendor(planning.WithNodeVendor(reqs, node)), nil
}

// PrioritySchedulingStore is what TurnOffUnrunPriorityScheduling reads and
// writes (*store.Store satisfies it).
type PrioritySchedulingStore interface {
	PriorityNodeReader
	DataStepDone(name string) (bool, error)
	DeploymentsWithPrioritySchedulingOn() ([]store.Deployment, error)
	DeploymentRequirementsFor(ids []uint) (map[uint]nodelabel.Requirements, error)
	CompletePrioritySchedulingStep(reasons map[uint]store.PriorityOffReason) (int64, error)
}

// TurnOffUnrunPriorityScheduling is a one-time data step
// (store.DataStepPriorityScheduling): it stores the priority switch off on
// every deployment whose launch leaves it out (StoredPriorityScheduling), so
// the stored switch is the one the deployment runs with, and each such
// deployment gets a timeline event naming why. Create and edit store only
// that value; rows an earlier create judged without the named node's vendor
// (an Ascend deployment stored on) are brought to it here.
//
// It runs at the start of a server that owns its store (applyStartupState),
// before anything reads the rows, until it has run once on the database; a
// business generation of a multi-member cluster skips the startup steps, as
// it does normalizeLaunchConfigs, so it does not run there. Its writes and
// its record are one transaction, and once the record is there it reads
// nothing. A fresh database has it
// recorded by its migration, with nothing to judge. A row whose placement or
// launch cannot be read is left as stored and returned in skipped with why,
// for the caller to log; the step still completes - an edit of that row
// judges its switch - so one such row neither keeps the server from
// starting nor makes every start read the table. The error is for the store
// failing, and leaves the step to the next start. The first result is how
// many deployments it turned off.
func TurnOffUnrunPriorityScheduling(st PrioritySchedulingStore) (int64, map[uint]error, error) {
	done, err := st.DataStepDone(store.DataStepPriorityScheduling)
	if err != nil || done {
		return 0, nil, err
	}
	deps, err := st.DeploymentsWithPrioritySchedulingOn()
	if err != nil {
		return 0, nil, err
	}
	ids := make([]uint, len(deps))
	for index := range deps {
		ids[index] = deps[index].ID
	}
	reqs := map[uint]nodelabel.Requirements{}
	if len(ids) > 0 {
		if reqs, err = st.DeploymentRequirementsFor(ids); err != nil {
			return 0, nil, err
		}
	}
	off := map[uint]store.PriorityOffReason{}
	skipped := map[uint]error{}
	for index := range deps {
		dep := &deps[index]
		pd, err := planning.PDOf(dep.Placement)
		if err != nil {
			skipped[dep.ID] = fmt.Errorf("placement: %w", err)
			continue
		}
		vendor, err := PriorityVendor(st, dep, reqs[dep.ID])
		if err != nil {
			return 0, skipped, fmt.Errorf("read priority node for deployment %d: %w", dep.ID, err)
		}
		refusal, err := storedPriorityRefusal(dep, vendor, pd != nil)
		if err != nil {
			skipped[dep.ID] = fmt.Errorf("launch: %w", err)
			continue
		}
		if refusal != nil {
			off[dep.ID] = store.PriorityOffReason{Code: refusal.Code, Params: refusal.Params}
		}
	}
	changed, err := st.CompletePrioritySchedulingStep(off)
	return changed, skipped, err
}
