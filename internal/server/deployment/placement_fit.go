package deployment

import (
	"encoding/json"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// CheckRequestPinnedParallelism refuses a request whose stated degrees do not
// fit the cards its placement pins (planning.CheckPinnedParallelism): create,
// evaluate and edit judge the same rule. dp is the data-parallel degree of
// the materialized launch. An automatic request's cards are the scheduler's
// pick, which it does not keep (StoredPlacement), so they pin nothing to
// judge.
func CheckRequestPinnedParallelism(req *dto.DeployRequest, dp int) error {
	if IsAutomaticPlacement(req) {
		return nil
	}
	placement, err := requestPlacement(req)
	if err != nil {
		return err
	}
	return planning.CheckPinnedParallelism(placement, max(req.NNodes, 1), dp)
}

// CheckEditPinnedParallelism is the rule on the pinned cards for an edit of
// stored, with launch the configuration req materializes to: judged only
// when the edit changes what the rule reads - the placement, or the launch
// configuration and arguments the data-parallel degree comes from - so an
// edit of other fields still saves a deployment stored before the rule
// (GWKS-582/589). The edit and its preview (Evaluate with a deployment id)
// decide with this one function.
func CheckEditPinnedParallelism(engine string, req *dto.DeployRequest, launch deploy.Materialized, stored *store.Deployment) error {
	fitErr, dpErr := checkEditPinnedParallelism(engine, req, launch, stored)
	if dpErr != nil {
		return dpErr
	}
	return fitErr
}

// checkEditPinnedParallelism is CheckEditPinnedParallelism with its two
// failures apart: the rule's refusal, and a data-parallel degree the launch
// states that cannot be read (the rule is then not judged). The data-parallel
// degree is read from launch alone.
func checkEditPinnedParallelism(engine string, req *dto.DeployRequest, launch deploy.Materialized, stored *store.Deployment) (fitErr, dpErr error) {
	if !editChangesPinnedParallelism(req, launch, stored) {
		return nil, nil
	}
	dp, err := deploy.PlacementDataParallel(engine, launch.Quick.DP, launch.TemplateResidual, launch.UserResidual)
	if err != nil {
		return nil, err
	}
	return CheckRequestPinnedParallelism(req, dp), nil
}

// editChangesPinnedParallelism reports whether an edit of stored changes
// what the rule on the pinned cards reads. A create (no stored row) always
// does.
func editChangesPinnedParallelism(req *dto.DeployRequest, launch deploy.Materialized, stored *store.Deployment) bool {
	if stored == nil {
		return true
	}
	edited := StoredPlacement(req.Placement, IsAutomaticPlacement(req) && req.NNodes <= 1)
	return !SameStoredPlacement(stored.Placement, edited) ||
		!SameJSON(stored.QuickParams, LaunchConfigJSON(launch.Quick)) ||
		deploy.FormatArgsText(launch.UserResidual) != stored.ExtraArgs
}

// SameStoredPlacement reports whether an edited placement says what the
// stored column means: the column's own text, or the document the draft
// reads it as (planning.StoredPlacementDocument), so a row an older server
// stored with keys or values the document leaves out, sent back unchanged
// as its draft, is no change (GWKS-596).
//
// Both sides are compared as the save writes a multi-node placement: the
// save fills in a pipeline degree the placement leaves out (one per group,
// PrepareDistributedDeployRequest) before it compares, so an unstated pp
// and pp 1 are the same placement there, and a row an older server stored
// without pp is unchanged when its draft comes back with it.
func SameStoredPlacement(stored string, edited *placement.Document) bool {
	text := documentJSON(edited)
	if SameJSON(stored, text) {
		return true
	}
	doc, err := planning.StoredPlacementDocument(stored)
	if err != nil {
		return false
	}
	doc, edited = canonicalPDPlacement(doc), canonicalPDPlacement(edited)
	if SameJSON(documentJSON(doc), documentJSON(edited)) {
		return true
	}
	return SameJSON(documentJSON(withStatedPipeline(doc)), documentJSON(withStatedPipeline(edited)))
}

// withStatedPipeline is a multi-node placement (it lists units) with an
// unstated pipeline degree stated as one, as the save writes it; any other
// placement as it is.
func withStatedPipeline(doc *placement.Document) *placement.Document {
	if doc == nil || len(doc.Units) == 0 || doc.PP != nil || doc.TP == nil {
		return doc
	}
	out := doc.Clone()
	one := 1
	out.PP = &one
	return out
}

// WithStoredUnits is an edited multi-node placement with the deployment's
// stored replicas (the placement's units). An edit does not move them: PUT
// /deployments/{id}/replicas does, and writes the node list with them, which
// is what the controller starts ranks on and a node deletion checks. So an
// edit that leaves the units out keeps the stored ones; one that names other
// units is refused before this (the draft locks placement.units).
func WithStoredUnits(stored string, edited *placement.Document) (*placement.Document, error) {
	current, err := planning.StoredPlacementDocument(stored)
	if err != nil {
		return nil, err
	}
	if current == nil || len(current.Units) == 0 || (edited != nil && len(edited.Units) > 0) {
		return edited, nil
	}
	out := edited.Clone()
	if out == nil {
		out = &placement.Document{}
	}
	out.Units = current.Units
	return out, nil
}

// SameLockedPlacement ignores only equivalent PD mode names in an edit.
func SameLockedPlacement(was, edited *placement.Document) bool {
	return SameJSON(canonicalPDPlacement(was), canonicalPDPlacement(edited))
}

func canonicalPDPlacement(p *placement.Document) *placement.Document {
	if p == nil || p.PD == nil || p.PD.Mode == pdmode.CanonicalName(p.PD.Mode) {
		return p
	}
	out := p.Clone()
	out.PD.Mode = pdmode.CanonicalName(out.PD.Mode)
	return out
}

// UnitsChanged reports whether an edit's placement puts the replicas on
// other nodes than the draft's (was): each replica's ranks, node by node in
// rank order. The cards a rank pins are the edit's like any other placement
// field; the nodes are the replicas' (PUT /deployments/{id}/replicas), which
// write the node list with them. Units the edit leaves out keep the stored
// ones (WithStoredUnits).
func UnitsChanged(was, edited *placement.Document) bool {
	if edited == nil || len(edited.Units) == 0 {
		return false
	}
	var stored []placement.Unit
	if was != nil {
		stored = was.Units
	}
	return !slices.EqualFunc(stored, edited.Units, func(a, b placement.Unit) bool {
		return slices.EqualFunc(a.Ranks(), b.Ranks(), func(x, y placement.Rank) bool { return x.NodeUUID == y.NodeUUID })
	})
}

// KeepStoredPlacement is the placement column an edit stores: the stored
// text when the edited placement says what it means (SameStoredPlacement),
// so an edit that did not touch it does not rewrite it, otherwise the
// edited document.
func KeepStoredPlacement(stored string, edited *placement.Document) string {
	if SameStoredPlacement(stored, edited) {
		return stored
	}
	if edited == nil {
		return "null"
	}
	return documentJSON(edited)
}

func documentJSON(doc *placement.Document) string {
	if doc == nil {
		return ""
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// SameJSON compares two JSON documents (text) or values by what they say: an
// empty, null or empty-object document is the same as none, and text that
// is not JSON is compared as written. It is the one comparison an edit
// uses to tell whether a stored column changed.
func SameJSON(a, b any) bool {
	left, _ := json.Marshal(normalizeJSON(a))
	right, _ := json.Marshal(normalizeJSON(b))
	return string(left) == string(right)
}

func normalizeJSON(value any) any {
	var raw []byte
	switch typed := value.(type) {
	case string:
		raw = []byte(strings.TrimSpace(typed))
	case nil:
		return nil
	default:
		var err error
		if raw, err = json.Marshal(typed); err != nil {
			return value
		}
	}
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return string(raw)
	}
	if object, ok := out.(map[string]any); ok && len(object) == 0 {
		return nil
	}
	return out
}
