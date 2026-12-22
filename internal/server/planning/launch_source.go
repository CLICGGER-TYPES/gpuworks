package planning

import (
	"encoding/json"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// LaunchSource is the launch-side half of a deployment that is not an estimate
// input: which deployment this is, the runtime image it confirmed and the
// container override layer.
//
// The api preview and the controller build one each - from a request, and from
// a stored row - so both hand the launch assembly the same shape instead of a
// row struct one of them does not have. It is a value the server derives and
// never a column: no json tags, no dto, nothing persisted (plan §3.2 allows
// in-memory types).
type LaunchSource struct {
	// DeploymentID names the deployment in messages; a preview that has not
	// created one yet leaves it zero.
	DeploymentID uint
	// Image is the runtime image ref the deployment runs.
	Image string
	// Overrides is the deployment's own container override layer.
	Overrides deploy.ContainerOverrides
	// ManagedDirGroup names the deployment's managed directories on a node
	// (proto.ManagedDirGroupKey); empty for a deployment not created yet.
	ManagedDirGroup string
	// Resources is the deployment's own layer of the container limits (ADR
	// 0121); zero inherits the template's and the site default.
	Resources deploy.ResourceLayer
}

// LaunchSourceFromDeployment reads the source off a stored deployment row. It
// is the controller's one assembly point for these facts.
func LaunchSourceFromDeployment(dep *store.Deployment) LaunchSource {
	if dep == nil {
		return LaunchSource{}
	}
	source := LaunchSource{DeploymentID: dep.ID, Image: strings.TrimSpace(dep.Image),
		Resources: DeploymentResourceLayer(dep)}
	if !dep.CreatedAt.IsZero() {
		// A row that was never stored has no identity a directory could keep.
		source.ManagedDirGroup = proto.ManagedDirGroupKey(dep.ID, dep.CreatedAt.Unix())
	}
	if strings.TrimSpace(dep.ContainerOverrides) != "" {
		_ = json.Unmarshal([]byte(dep.ContainerOverrides), &source.Overrides)
	}
	return source
}

// LaunchSourceFromRequest reads the same facts off an evaluation or create
// request: the image it states, the override layer the api already decoded
// and the deployment's own container limits. It is the preview's one assembly
// point, which is why it takes the decoded values rather than the request type:
// the wire type belongs to the api layer and this package must not read it.
func LaunchSourceFromRequest(image string, overrides deploy.ContainerOverrides, resources deploy.ResourceLayer) LaunchSource {
	return LaunchSource{Image: strings.TrimSpace(image), Overrides: overrides, Resources: resources}
}

// RequestedAPIPort is the API port a stored deployment's own command states
// (deploy.RequestedAPIPort), 0 when the platform assigns it. Only a
// single-node, non-PD deployment requests one: the ranks of a multi-node or
// PD deployment share one command and keep the ports the platform assigns.
// The request was checked when the deployment was created or edited, so a
// stored row that no longer reads as one requests nothing.
func RequestedAPIPort(dep *store.Deployment) int {
	if dep == nil || dep.NNodes > 1 {
		return 0
	}
	if pd, err := PDOf(dep.Placement); err != nil || pd != nil {
		return 0
	}
	extraArgs, err := deploy.ParseArgsText(dep.ExtraArgs)
	if err != nil {
		return 0
	}
	var templateArgs []string
	if selection, err := deploy.DecodeCatalogSelection([]byte(dep.CatalogSelectionSnapshot)); err == nil {
		templateArgs = selection.ExtraArgs
	}
	port, err := deploy.RequestedAPIPort(extraArgs, templateArgs, LaunchSourceFromDeployment(dep).Overrides)
	if err != nil {
		return 0
	}
	return port
}
