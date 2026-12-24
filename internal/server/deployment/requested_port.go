package deployment

import (
	"fmt"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// requestedAPIPort is the API port the request's own command states
// (deploy.RequestedAPIPort over the user's extra arguments, the template's
// arguments templateArgs and the manual command), 0 when the platform assigns
// it. Only a single-node, non-PD request states one (planning.RequestedAPIPort
// reads a stored deployment the same way); a multi-node or PD request whose
// user command states a port is refused (deploy.MultiRankAPIPortStated),
// unless it is an edit (stored) that keeps the command it had. A port that is
// no TCP port, a manual command stating several, or several replicas pinned
// to one node are refused; field is where.
func (s *Service) requestedAPIPort(req *dto.DeployRequest, templateArgs []string, stored uint) (port int, field string, err error) {
	overrides, overridesErr := RequestContainerOverrides(req.ContainerOverrides)
	field = deploy.ParamFieldExtraArgs
	if overridesErr == nil && deploy.CommandMode(overrides.CommandMode) == deploy.CommandManual {
		field = fieldContainerCmd
	}
	if overridesErr != nil {
		return 0, field, nil //nolint:nilerr // Overrides that do not decode are refused by the request validation.
	}
	extraArgs, argsErr := deploy.ParseArgsText(req.ExtraArgs)
	if argsErr != nil {
		return 0, field, nil //nolint:nilerr // Extra arguments that do not parse are refused when they are materialized.
	}
	pd, pdErr := placementPD(req)
	if pdErr != nil {
		return 0, field, nil //nolint:nilerr // A placement that does not parse is refused by its own step.
	}
	if req.NNodes > 1 || pd != nil {
		if deploy.MultiRankAPIPortStated(extraArgs, overrides) && !s.keepsStoredCommand(stored, req.ExtraArgs, overrides) {
			variable := "${GPUWORKS_API_PORT}"
			return 0, field, productError(messages.ErrorAPIPortMultiRank,
				"a multi-node or PD deployment cannot state its API port: the platform assigns each rank its own; remove --port from the extra arguments, or write --port "+variable+" in a manual command",
				map[string]any{"flag": "--port", "variable": variable})
		}
		return 0, field, nil
	}
	port, err = deploy.RequestedAPIPort(extraArgs, templateArgs, overrides)
	if err == nil && port > 0 && pinnedToOneNode(req) && req.Replicas > 1 {
		err = productError(messages.ErrorRequestedAPIPortReplicas,
			fmt.Sprintf("%d replicas pinned to one node cannot all listen on port %d; run one replica, place them automatically, or let the platform assign the port", req.Replicas, port),
			map[string]any{"port": port, "replicas": req.Replicas})
	}
	return port, field, err
}

// keepsStoredCommand reports whether an edit of the deployment stored leaves
// its extra arguments and its command as they were: a deployment stored
// before a rule keeps launching as it did, and an edit of something else does
// not have to fix it first.
func (s *Service) keepsStoredCommand(stored uint, extraArgs string, overrides deploy.ContainerOverrides) bool {
	if stored == 0 {
		return false
	}
	dep, err := s.d.Store.GetDeployment(stored)
	if err != nil {
		return false
	}
	was := planning.LaunchSourceFromDeployment(dep).Overrides
	storedArgs, storedErr := deploy.ParseArgsText(EditableExtraArgs(dep))
	args, argsErr := deploy.ParseArgsText(extraArgs)
	return storedErr == nil && argsErr == nil && slices.Equal(storedArgs, args) &&
		was.CommandMode == overrides.CommandMode && strings.TrimSpace(was.CmdDisplay) == strings.TrimSpace(overrides.CmdDisplay)
}

// pinnedToOneNode reports whether every replica of a single-node request runs
// on the one node the operator named.
func pinnedToOneNode(req *dto.DeployRequest) bool {
	return !IsAutomaticPlacement(req) && strings.TrimSpace(req.NodeUUID) != "" && len(req.NodeUUIDs) <= 1
}

// checkRequestedAPIPort answers the evaluation about the request's own API
// port: an invalid one is refused; one taken on the node the preview serves
// from is refused for a node the operator named, and said for an automatic
// placement, whose replica the controller places on a node where it is free;
// a port outside a Kubernetes entry's engine port range is said too.
func (r *evaluateState) checkRequestedAPIPort() {
	port, field, err := r.s.requestedAPIPort(r.req, r.selection.ExtraArgs, r.excludeDeployment)
	if r.errs.add(field, err) || port <= 0 {
		return
	}
	r.resp.RequestedAPIPort = port
	// Each node holds one replica on the port: growing the deployment later
	// waits while no other node has it free.
	r.resp.Warnings = append(r.resp.Warnings, messages.NewWarning(messages.WarningRequestedAPIPortScaling, map[string]any{"port": port}))
	for _, node := range r.rankNodes {
		if node == nil || !r.s.requestedPortTaken(node, port, r.excludeDeployment) {
			continue
		}
		params := map[string]any{"port": port, "node": node.DisplayName()}
		if IsAutomaticPlacement(r.req) {
			r.resp.Warnings = append(r.resp.Warnings, messages.NewWarning(messages.WarningRequestedAPIPortTaken, params))
			continue
		}
		r.errs.add(field, productError(messages.ErrorRequestedAPIPortTaken,
			fmt.Sprintf("port %d is taken on node %s; the deployment runs on the port its command states or not at all", port, node.DisplayName()), params))
	}
	r.resp.Warnings = append(r.resp.Warnings, r.s.kubeEnginePortWarnings(port)...)
}

// CheckRequestedAPIPort refuses what the evaluation refuses about a create or
// edit request's own API port: a port that is none, several replicas pinned
// to one node, or a port taken on the node the operator named. An automatic
// placement is left to the controller, which places the replica where the
// port is free. An edit names its deployment (excludeDeployment), whose own
// instances the edit replaces and take no port from it.
func (s *Service) CheckRequestedAPIPort(req *dto.DeployRequest, templateArgs []string, excludeDeployment uint) error {
	port, _, err := s.requestedAPIPort(req, templateArgs, excludeDeployment)
	if err != nil || port <= 0 || !pinnedToOneNode(req) {
		return err
	}
	node, err := s.d.Store.NodeByUUID(req.NodeUUID)
	if err != nil {
		return nil //nolint:nilerr // An unknown node is refused by the placement step.
	}
	if s.requestedPortTaken(node, port, excludeDeployment) {
		return productError(messages.ErrorRequestedAPIPortTaken,
			fmt.Sprintf("port %d is taken on node %s; the deployment runs on the port its command states or not at all", port, node.DisplayName()),
			map[string]any{"port": port, "node": node.DisplayName()})
	}
	return nil
}

// requestedPortTaken reports whether port is taken on node for the request
// (network.RequestedPortTaken). An edit's own instances (excludeDeployment)
// take no port from it: the edit replaces them. The check is best effort: a
// node whose instances cannot be read reports nothing taken.
func (s *Service) requestedPortTaken(node *store.Node, port int, excludeDeployment uint) bool {
	instances, err := s.d.Store.InstancesForNode(node.ID)
	if err != nil {
		return false
	}
	others := make([]store.Instance, 0, len(instances))
	for _, instance := range instances {
		if excludeDeployment == 0 || instance.DeploymentID != excludeDeployment {
			others = append(others, instance)
		}
	}
	inv := network.Inventory(*node)
	if inv != nil && excludeDeployment != 0 {
		// A listener on a port the edit's own instances hold is theirs.
		own := network.TakenEnginePorts(nil, instances)
		if own[port] && !network.TakenEnginePorts(nil, others)[port] {
			inv = nil
		}
	}
	return network.RequestedPortTaken(inv, others, port)
}

// kubeEnginePortWarnings says when port lies outside the engine port range
// of a Kubernetes entry: an instance on that entry's nodes binds it anyway,
// outside the ports the entry set aside for engines. The range is read the
// way the controller reads it; an entry stating none keeps the node's own.
func (s *Service) kubeEnginePortWarnings(port int) []messages.Warning {
	clusters, err := s.d.Store.KubeClusters()
	if err != nil {
		return nil
	}
	var warnings []messages.Warning
	for _, cluster := range clusters {
		r, err := proto.ParsePortRange(strings.TrimSpace(cluster.EnginePorts))
		if err != nil || (port >= r.Start && port <= r.End) {
			continue
		}
		warnings = append(warnings, messages.NewWarning(messages.WarningRequestedAPIPortOutsideKubeRange,
			map[string]any{"port": port, "cluster": cluster.Name, "start": r.Start, "end": r.End}))
	}
	return warnings
}
