package marketplace

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

var (
	errPlanMissing = errors.New("unknown published plan")
	errDelisted    = errors.New("plan no longer distributed")
	errReplaced    = errors.New("new current release")
)

func (x snapshot) selected(now time.Time, ref dto.CommunityRelease) (Plan, error) {
	if _, found := x.revoked[ref.ReleaseID]; found {
		return Plan{}, ErrRevoked
	}
	index, err := x.current(now)
	if err != nil {
		return Plan{}, err
	}
	row, err := index.lookup(ref)
	if err != nil {
		return Plan{}, err
	}
	if row == nil {
		return Plan{}, errPlanMissing
	}
	if row.ReleaseID != ref.ReleaseID {
		return Plan{}, errReplaced
	}
	return *row, nil
}

func (s *Service) display(ctx context.Context, h Hub, plan Detail) (*dto.CommunityDisplay, error) {
	path := "plans/" + url.PathEscape(plan.PlanID) + "/display?release_id=" + url.QueryEscape(plan.ReleaseID)
	raw, err := s.get(ctx, h, path)
	if errors.Is(err, ErrUnavailable) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out dto.CommunityDisplay
	if decodeDocument(raw, &out, "gpu_count", "min_vram_gb") != nil || out.PlanID != plan.PlanID || out.ReleaseID != plan.ReleaseID || out.PublisherID != plan.PublisherID ||
		out.GPUCount != nil && *out.GPUCount < 1 || out.MinVRAMGB != nil && *out.MinVRAMGB < 1 {
		return nil, ErrUntrusted
	}
	return &out, nil
}

// PlanDetail does not issue a ticket, acquire a grant or fetch an artifact.
func (p *Previews) PlanDetail(ctx context.Context, ref dto.CommunityRelease, access dto.CommunityCatalogAccess) (dto.CommunityResolvedDetail, error) {
	out, err := p.planDetail(ctx, ref, access, releaseOptions{display: true})
	if err != nil {
		return nil, catalogError(err)
	}
	if out.ResolutionSource == dto.CommunityResolutionRelease {
		return dto.CommunityReleaseDetail{
			CommunityReleaseSummary: out.CommunityReleaseSummary, CommunityDetailFields: out.CommunityDetailFields,
			ResolutionSource: out.ResolutionSource, LastVerifiedAt: *out.LastVerifiedAt,
		}, nil
	}
	return out.CommunityPlanDetail, nil
}

type checkedRelease struct {
	dto.CommunityPlanDetail
	trust    snapshot
	signed   []byte
	previous *marketstate.CommunityComparison
}

func (p *Previews) planDetail(ctx context.Context, ref dto.CommunityRelease, access dto.CommunityCatalogAccess, opts releaseOptions) (checkedRelease, error) {
	var out checkedRelease
	hub, err := p.resolveHub(ref.Hub)
	if err != nil {
		return out, err
	}
	ref.Hub = hub
	if !idPattern.MatchString(ref.PlanID) || !idPattern.MatchString(ref.ReleaseID) {
		return out, errPlanMissing
	}
	s := p.catalog
	indexed := false
	opts.account = access.Account
	opts.refresh = func(ctx context.Context, hub string) error {
		indexed = true
		if !opts.display {
			return p.refreshCatalog(ctx, hub, refreshNow)
		}
		return p.syncIfDue(ctx, hub)
	}
	result, err := s.resolveRelease(ctx, ref, opts)
	plan, d, x := result.indexed, result.detail, result.trust
	display := result.display
	if err == nil && plan != nil && s.bundle == nil {
		display, err = s.display(ctx, x.hub, d)
	}
	if err != nil {
		if indexed && (errors.Is(err, errReplaced) || errors.Is(err, errDelisted) || errors.Is(err, errPlanMissing)) {
			p.invalidateCatalog(hub)
		}
		return out, err
	}
	out.LastVerifiedAt = &result.verifiedAt
	if plan != nil {
		gpus, err := p.visibleGPUs(ctx, access)
		if err != nil {
			return out, err
		}
		out.CommunityCatalogItem = catalogItem(hub, *plan, plan.clusterFit(gpus))
		out.ResolutionSource = dto.CommunityResolutionCatalog
		out.IndexRevision = x.row("index").Revision
	} else {
		out.ResolutionSource = dto.CommunityResolutionRelease
		out.CommunityReleaseSummary = dto.CommunityReleaseSummary{
			CommunityPlan: dto.CommunityPlan{CommunityRelease: ref, PublisherID: d.PublisherID, Source: d.Source,
				ModelKey: d.ModelKey, SpecName: d.SpecName, Version: d.Version, ManifestSHA: d.ManifestSHA, FileSHA: d.FileSHA},
			ConfigSHA: d.ConfigSHA, Format: d.Format, Size: d.Size, RiskCount: len(d.Risks), HighRiskCount: d.highRisks(),
			InstallState: "not_imported", GPUMatch: dto.CommunityFit{State: "unknown", Code: "REQUIREMENT_UNKNOWN"},
		}
	}
	out.CommunityDetailFields = dto.CommunityDetailFields{
		Image: d.Image, Weights: d.Weights, Args: d.Args, PreStartScript: d.PreStartScript, Display: display,
		MinClientCapabilities: d.Capabilities, Files: []dto.CommunityFile{}, Risks: []dto.CommunityRisk{}, Diff: []dto.CommunityDifference{},
	}
	for _, f := range d.Files {
		out.Files = append(out.Files, dto.CommunityFile{Path: f.Path, Size: f.Size, SHA256: f.SHA256})
	}
	for _, r := range d.Risks {
		out.Risks = append(out.Risks, dto.CommunityRisk{ID: r.ID, Level: r.Level, Code: r.Code, FieldPath: r.Field, Value: r.Value})
	}
	current, err := p.db.CommunityComparison(ctx, hub, d.PlanID, d.ReleaseID, d.ManifestSHA)
	if err != nil {
		return out, err
	}
	var spec *ic.InferenceSpec
	if current != nil {
		attachLocal(&out.CommunityCatalogItem, current.CommunityCurrent, false)
		if out.InstallState == "unknown" || (current.PublisherKind == "official") != (d.Source == "official") {
			return out, marketstate.ErrConflict
		}
		if current.ReleaseID != d.ReleaseID {
			out.Diff = readDifferences(current, plan, d)
		}
		if plan != nil && out.InstallState == "imported" {
			spec, err = p.installedSpec(x, *plan, d, current.ReceivedFileSHA)
			if err != nil {
				return out, err
			}
		}
	}
	if access.ReadConfiguration {
		yaml, err := s.configuration(ctx, x.hub, d)
		if err != nil {
			return out, err
		}
		out.YAML = yaml
		if plan != nil && spec == nil && yaml != "" {
			doc, err := ic.ParseYAML([]byte(yaml))
			if err == nil && len(doc.Models) == 1 && doc.Models[0].ModelID == d.ModelKey && len(doc.Models[0].Specs) == 1 && doc.Models[0].Specs[0].Name == d.SpecName {
				spec = &doc.Models[0].Specs[0]
			}
		}
	}
	out.Checks, err = p.resourceChecks(ctx, plan, d, spec, access, out.GPUMatch)
	if err != nil {
		return out, err
	}
	if !opts.display {
		// No copy is locked or written during an inventory read. Reject the
		// preview if the local pointer or its comparison changed while waiting.
		latest, err := p.db.CommunityComparison(ctx, hub, d.PlanID, d.ReleaseID, d.ManifestSHA)
		if err != nil {
			return out, err
		}
		if (current == nil) != (latest == nil) || current != nil && *current != *latest {
			return out, marketstate.ErrConflict
		}
	}
	result, err = s.recheckRelease(ctx, ref, result)
	if err != nil {
		return out, err
	}
	out.trust, out.signed, out.previous = result.trust, d.Signed, current
	return out, nil
}

func readDifferences(c *marketstate.CommunityComparison, p *Plan, d Detail) []dto.CommunityDifference {
	diffs := []dto.CommunityDifference{}
	engine, quantization := c.Engine, c.Quantization
	if p != nil {
		engine, quantization = p.Engine, p.Quantization
	}
	oldArgs := c.Args
	var args []string
	if json.Unmarshal([]byte(oldArgs), &args) == nil {
		canonical, _ := json.Marshal(args)
		oldArgs = string(canonical)
	}
	nextArgs, _ := json.Marshal(d.Args)
	for _, pair := range []dto.CommunityDifference{
		{Field: "version", From: c.Version, To: d.Version}, {Field: "spec_name", From: c.OriginalSpecName, To: d.SpecName},
		{Field: "engine", From: c.Engine, To: engine}, {Field: "quantization", From: c.Quantization, To: quantization},
		{Field: "image", From: c.Image, To: d.Image},
		{Field: "context_length", From: ic.ContextLimit(oldArgs), To: ic.ContextLimit(string(nextArgs))},
		{Field: "args", From: oldArgs, To: string(nextArgs)},
		{Field: "pre_start_script", From: c.PreStartScript, To: d.PreStartScript},
	} {
		if pair.From != pair.To {
			diffs = append(diffs, pair)
		}
	}
	if sources, err := ic.DecodeWeightSources(c.WeightSources); err == nil {
		if previous := officialspec.WeightSummary(ic.Weights{Sources: sources}); previous != d.Weights {
			diffs = append(diffs, dto.CommunityDifference{Field: "weights", From: previous, To: d.Weights})
		}
	}
	return diffs
}

// Only a matching, independently verified local original can supply placement
// and weight facts missing from the signed summary. This path has no writes.
func (p *Previews) installedSpec(x snapshot, plan Plan, d Detail, file string) (*ic.InferenceSpec, error) {
	files, ok := p.imports.(interface{ Received(string) ([]byte, error) })
	if !ok {
		return nil, nil
	}
	raw, err := files.Received(file)
	if err != nil {
		return nil, err
	}
	a, err := splitArtifact(raw)
	if err != nil {
		return nil, err
	}
	v, err := x.verifyArtifact(p.catalog.now(), a, raw)
	if err != nil {
		return nil, err
	}
	if !d.matches(&plan, v) {
		return nil, ErrMismatch
	}
	return &v.Catalog.Models[0].Specs[0], nil
}

func (p *Previews) resourceChecks(ctx context.Context, plan *Plan, d Detail, spec *ic.InferenceSpec, access dto.CommunityCatalogAccess, fit dto.CommunityFit) (dto.CommunityChecks, error) {
	unknown := dto.CommunityFit{State: "unknown", Code: "REQUIREMENT_UNKNOWN"}
	checks := dto.CommunityChecks{CardCount: unknown, VRAM: unknown, Placement: unknown, Image: unknown, Weights: unknown}
	if access.Nodes && p.inventory != nil && (plan != nil || access.Images || access.Models) {
		var image, weights string
		if access.Images {
			image = d.Image
		}
		if access.Models {
			weights = d.Weights
		}
		var err error
		// A signed summary can identify a missing dependency. It cannot
		// identify a compatible device or prove placement without a row.
		checks, err = p.inventory.CheckResources(ctx, func(g chipmatch.GPU) bool {
			return plan != nil && plan.hardwareMatch(g) == "match"
		}, spec, image, weights)
		if err != nil {
			return checks, err
		}
		if fit.State == "unknown" {
			checks.CardCount, checks.VRAM, checks.Placement = unknown, unknown, unknown
		}
	}
	checks.DeploymentPermission = dto.CommunityFit{State: "mismatch", Code: messages.ErrorCommunityDeploy}
	if access.Deploy {
		checks.DeploymentPermission = dto.CommunityFit{State: "match", Code: "DEPLOYMENT_ALLOWED"}
	}
	return checks, nil
}
