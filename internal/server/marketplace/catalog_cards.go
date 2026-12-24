package marketplace

import (
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

func gpuDeclaration(g chipmatch.Predicate) dto.CommunityGPU {
	return dto.CommunityGPU{Vendor: g.Vendor, Name: g.Name, CC: g.CC, ArchID: g.ArchID}
}

func catalogItem(hub string, p Plan, fit dto.CommunityFit) dto.CommunityCatalogItem {
	out := dto.CommunityCatalogItem{
		CommunityReleaseSummary: dto.CommunityReleaseSummary{
			CommunityPlan: dto.CommunityPlan{
				CommunityRelease: dto.CommunityRelease{Hub: hub, PlanID: p.PlanID, ReleaseID: p.ReleaseID},
				Source:           p.Source, PublisherID: p.PublisherID, ModelKey: p.ModelKey, SpecName: p.SpecName,
				Version: p.Version, ManifestSHA: p.ManifestSHA, FileSHA: p.FileSHA,
			},
			ConfigSHA: p.ConfigSHA, Format: p.Format, Size: p.Size,
			RiskCount: p.RiskCount, HighRiskCount: p.HighRiskCount,
			InstallState: "not_imported", GPUMatch: fit,
		},
		TitleZH: p.TitleZH, TitleEN: p.TitleEN, Recommended: p.Recommended,
		Engine: p.Engine, Quantization: p.Quantization, GPUs: gpuDeclaration(p.GPUs),
	}
	for _, u := range p.Unsupported {
		out.Unsupported = append(out.Unsupported, dto.CommunityExclusion{GPUs: gpuDeclaration(predicate(u.GPUs)), Quantization: u.Quantization, Reason: u.Reason})
	}
	return out
}

func attachLocal(item *dto.CommunityCatalogItem, c marketstate.CommunityCurrent, stale bool) {
	item.Local = &dto.CommunityLocalVersion{CopyID: c.CopyID, Revision: c.Revision, ReleaseID: c.ReleaseID, Version: c.Version}
	switch {
	case item.PublisherID != c.PublisherID || item.ModelKey != c.ModelKey:
		item.InstallState = "unknown"
	case item.ReleaseID == c.ReleaseID && item.ManifestSHA == c.ManifestSHA:
		item.InstallState = "imported"
	case stale || item.ReleaseID == c.ReleaseID:
		item.InstallState = "unknown"
	default:
		item.InstallState = "update_available"
	}
}

func (p Plan) hardwareMatch(gpu chipmatch.GPU) string {
	uncertain := chipmatch.Incomplete(gpu, p.GPUs)
	if !uncertain && !chipmatch.Evaluate(gpu, p.GPUs).Matched {
		return "mismatch"
	}
	for _, u := range p.Unsupported {
		if q := strings.TrimSpace(u.Quantization); q != "" && !strings.EqualFold(q, strings.TrimSpace(p.Quantization)) {
			continue
		}
		veto := predicate(u.GPUs)
		if chipmatch.Incomplete(gpu, veto) {
			uncertain = true
			continue
		}
		if chipmatch.Evaluate(gpu, veto).Matched {
			return "mismatch"
		}
	}
	if uncertain {
		return "unknown"
	}
	if p.matches(gpu) {
		return "match"
	}
	return "mismatch"
}

func (p Plan) clusterFit(gpus []chipmatch.GPU) dto.CommunityFit {
	if len(gpus) == 0 {
		return dto.CommunityFit{State: "unknown", Code: "GPU_INVENTORY_UNKNOWN"}
	}
	fit := dto.CommunityFit{State: "mismatch", Code: "GPU_MODEL_MISMATCH"}
	for _, gpu := range gpus {
		switch p.hardwareMatch(gpu) {
		case "match":
			return dto.CommunityFit{State: "match", Code: "GPU_MODEL_MATCH", Params: map[string]string{"model": gpu.Name}}
		case "unknown":
			fit = dto.CommunityFit{State: "unknown", Code: "GPU_FACTS_INCOMPLETE"}
		}
	}
	return fit
}
