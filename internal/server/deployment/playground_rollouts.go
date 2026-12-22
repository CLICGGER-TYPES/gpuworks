package deployment

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// PlaygroundRollout describes one served name. The newest eligible deployment
// supplies the display and wake information for the group.
type PlaygroundRollout struct {
	Deployment           *store.Deployment
	Model                *store.Model
	Instances            []store.Instance
	Sleeping             bool
	InputModalities      []string
	ContinuousUsageStats bool
}

// PlaygroundRollouts reads the caller's deployments and instances. Requests
// address a served name, so only inputs shared by every eligible rollout of
// that name are advertised. Awake rollouts take precedence over asleep ones.
func PlaygroundRollouts(tenant *store.TenantStore, eligibleInstances func(*store.Deployment, []store.Instance) []store.Instance, getModel func(uint) (*store.Model, error)) ([]PlaygroundRollout, error) {
	deps, err := tenant.ListDeployments()
	if err != nil {
		return nil, err
	}
	type candidate struct {
		rollout PlaygroundRollout
		score   int
	}
	groups := make([][]candidate, 0, len(deps))
	byServedName := make(map[string]int, len(deps))
	for i := range deps {
		dep := &deps[i]
		if dep.State != store.DeployActive || strings.TrimSpace(dep.ServedName) == "" {
			continue
		}
		instances, err := tenant.InstancesForDeployment(dep.ID)
		if err != nil {
			return nil, err
		}
		if eligibleInstances != nil {
			instances = eligibleInstances(dep, instances)
		}
		score := playgroundDeploymentScore(instances)
		if score == 0 {
			continue
		}
		groupIndex, exists := byServedName[dep.ServedName]
		if exists && score < groups[groupIndex][0].score {
			continue
		}
		model, err := getModel(dep.ModelID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		entry := candidate{PlaygroundRollout{
			Deployment: dep, Model: model, Instances: instances, Sleeping: score == 1,
		}, score}
		switch {
		case !exists:
			byServedName[dep.ServedName] = len(groups)
			groups = append(groups, []candidate{entry})
		case score > groups[groupIndex][0].score:
			groups[groupIndex] = []candidate{entry}
		default:
			groups[groupIndex] = append(groups[groupIndex], entry)
		}
	}

	rollouts := make([]PlaygroundRollout, 0, len(groups))
	for _, group := range groups {
		rollout := group[0].rollout
		rollout.ContinuousUsageStats = true
		for _, entry := range group {
			r := entry.rollout
			inputs := PlaygroundInputModalities(r.Deployment, r.Model.InputModalities, r.Instances, r.Sleeping)
			if rollout.InputModalities == nil {
				rollout.InputModalities = inputs
			} else if inputs != nil {
				rollout.InputModalities = slices.DeleteFunc(rollout.InputModalities, func(value string) bool {
					return !slices.Contains(inputs, value)
				})
			}
			if rollout.ContinuousUsageStats && !playgroundContinuousUsage(r.Deployment, r.Instances, r.Sleeping) {
				rollout.ContinuousUsageStats = false
			}
		}
		rollouts = append(rollouts, rollout)
	}
	return rollouts, nil
}

// playgroundContinuousUsage reports whether every serving (or wakeable, when
// the rollout is sleeping) replica of dep supports stream_options.continuous_usage_stats.
func playgroundContinuousUsage(dep *store.Deployment, instances []store.Instance, sleeping bool) bool {
	selection, err := deploy.DecodeCatalogSelection([]byte(dep.CatalogSelectionSnapshot))
	var contract inferenceapi.Contract
	if err != nil || selection.Engine != dep.Engine || json.Unmarshal(selection.APIContract, &contract) != nil ||
		contract.ChatContinuousUsageStats == nil || *contract.ChatContinuousUsageStats {
		return true
	}
	// An edit may leave old replicas serving. Send only options accepted by
	// every possible recipient, including replicas a wake would reactivate.
	for i := range instances {
		inst := &instances[i]
		if inst.State != proto.InstRunning || inst.Headless || inst.APIPort <= 0 {
			continue
		}
		if !sleeping && planning.InstanceAsleep(inst) {
			continue
		}
		if selection.UsesValidatedImage(inst.Image) {
			return false
		}
	}
	return true
}

// playgroundDeploymentScore ranks the instances 2 when one can serve now, 1
// when all eligible replicas sleep, and 0 when no eligible replica exists.
func playgroundDeploymentScore(instances []store.Instance) int {
	score := 0
	for i := range instances {
		instance := &instances[i]
		if instance.State != proto.InstRunning || instance.Headless || instance.APIPort <= 0 {
			continue
		}
		if !planning.InstanceAsleep(instance) {
			return 2
		}
		score = 1
	}
	return score
}
