package marketplace

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
)

type DetailRisk struct {
	officialspec.Exposure
	Label string `json:"label"`
}

// Detail is authenticated independently from the compact offline manifest.
// Signed is retained for re-verification on receipt of the actual artifact.
type Detail struct {
	officialspec.Manifest
	Risks          []DetailRisk `json:"risks"`
	ManifestSHA    string       `json:"manifest_sha"`
	FileSHA        string       `json:"file_sha"`
	Size           int64        `json:"size"`
	Format         string       `json:"format"`
	Image          string       `json:"image"`
	Weights        string       `json:"weights"`
	Args           []string     `json:"args"`
	PreStartScript string       `json:"pre_start_script"`
	Signed         []byte       `json:"-"`
}

// The signed detail commits to the canonical offline manifest independently
// of the optional catalog row. Neither a display response nor an older row
// may supply fields missing from these claims.
func (x snapshot) signedDetail(now time.Time, plan, release string, raw []byte) (Detail, error) {
	if len(raw) == 0 || len(raw) > maxDocument {
		return Detail{}, ErrInvalid
	}
	_, body, err := open(raw, detailPurpose, x.keys.active(detailPurpose, now))
	if err != nil {
		return Detail{}, err
	}
	var d Detail
	if strictJSON(body, &d) != nil || d.Risks == nil || d.Args == nil || strings.TrimSpace(d.Image) == "" || strings.TrimSpace(d.Weights) == "" {
		return Detail{}, ErrInvalid
	}
	if d.PlanID != plan || d.ReleaseID != release || !validFile(d.FileSHA, d.Format, d.Size) {
		return Detail{}, ErrMismatch
	}
	d.Manifest.Risks = make([]officialspec.Risk, 0, len(d.Risks))
	for _, r := range d.Risks {
		if r.Value == "" || r.Label == "" || r.ID != "risk-"+digest([]byte(r.Code + "|" + r.Field + "|" + r.Value))[7:19] {
			return Detail{}, ErrMismatch
		}
		d.Manifest.Risks = append(d.Manifest.Risks, r.Risk)
	}
	if validateManifest(x.hub.ID, d.Manifest, d.Format) != nil {
		return Detail{}, ErrMismatch
	}
	encoded, err := json.Marshal(d.Manifest)
	if err != nil || digest(encoded) != d.ManifestSHA {
		return Detail{}, ErrMismatch
	}
	d.Signed = slices.Clone(raw)
	return d, nil
}

func (d Detail) highRisks() int {
	high := 0
	for _, r := range d.Risks {
		if r.Level == "high" {
			high++
		}
	}
	return high
}

func (d Detail) agrees(p Plan) bool {
	return d.PlanID == p.PlanID && d.ReleaseID == p.ReleaseID && d.PublisherID == p.PublisherID && d.Source == p.Source &&
		d.Version == p.Version && d.ModelKey == p.ModelKey && d.SpecName == p.SpecName && d.ConfigSHA == p.ConfigSHA &&
		d.ManifestSHA == p.ManifestSHA && d.FileSHA == p.FileSHA && d.Format == p.Format && d.Size == p.Size &&
		len(d.Risks) == p.RiskCount && d.highRisks() == p.HighRiskCount
}

func (x snapshot) detail(now time.Time, p Plan, raw []byte) (Detail, error) {
	d, err := x.signedDetail(now, p.PlanID, p.ReleaseID, raw)
	if err != nil {
		return Detail{}, err
	}
	if !d.agrees(p) {
		return Detail{}, ErrMismatch
	}
	return d, nil
}

// FetchDetail verifies the exact release without acquiring an artifact or
// creating a local binding. Service callers share one system request budget.
func (s *Service) FetchDetail(ctx context.Context, hub, plan, release string) (Detail, error) {
	ref := dto.CommunityRelease{Hub: hub, PlanID: plan, ReleaseID: release}
	result, err := s.resolveRelease(ctx, ref, releaseOptions{})
	if err == nil {
		result, err = s.recheckRelease(ctx, ref, result)
	}
	return result.detail, err
}

// VerifyOnline requires the exact signed detail and file. Unlike offline
// intake, a content-equivalent recompression cannot satisfy this API.
func (s *Service) VerifyOnline(ctx context.Context, hub, plan, release string, detail, data []byte) (Verified, error) {
	if !s.allowed() {
		return Verified{}, ErrOffline
	}
	x, err := s.snapshot(ctx, hub)
	if err != nil {
		return Verified{}, err
	}
	now := s.now()
	p, err := x.plan(now, plan, release)
	if err != nil {
		return Verified{}, err
	}
	d, err := x.detail(now, p, detail)
	if err != nil {
		return Verified{}, err
	}
	v, _, err := x.verifyDelivery(now, &p, d, data, p.FileSHA)
	if err != nil {
		return Verified{}, err
	}
	if !s.allowed() {
		return Verified{}, ErrOffline
	}
	return s.remember(ctx, x, v)
}

// A network delivery must exactly match the signed detail. Reusing a local
// original may retain a different offline wrapping of the same signed files.
func (x snapshot) verifyDelivery(now time.Time, p *Plan, d Detail, data []byte, expectedSHA string) (Verified, artifact, error) {
	if len(data) > MaxArtifactBytes || expectedSHA == d.FileSHA && int64(len(data)) != d.Size || digest(data) != expectedSHA {
		return Verified{}, artifact{}, ErrMismatch
	}
	a, err := splitArtifact(data)
	if err != nil {
		return Verified{}, artifact{}, err
	}
	v, err := x.verifyArtifact(now, a, data)
	if err != nil {
		return Verified{}, artifact{}, err
	}
	if !d.matches(p, v) {
		return Verified{}, artifact{}, ErrMismatch
	}
	return v, a, nil
}

func (d Detail) matches(p *Plan, v Verified) bool {
	model := v.Catalog.Models[0]
	spec := model.Specs[0]
	if v.ManifestSHA != d.ManifestSHA || v.Format != d.Format || d.Image != strings.TrimSpace(spec.Image) || d.Weights != v.Weights ||
		!slices.Equal(d.Args, spec.Args) || d.PreStartScript != spec.PreStartScript {
		return false
	}
	// The equal manifest digests settle which risks were declared. Their
	// displayed values have to be the ones derived from the actual files,
	// which can carry further local risks.
	for _, r := range d.Risks {
		if !slices.Contains(v.Risks, r.Exposure) {
			return false
		}
	}
	// verifyArtifact already reconstructed the signed configuration and
	// verified all files. Only a matching index row adds hardware claims.
	if p == nil {
		return true
	}
	quant := strings.TrimSpace(spec.Weights.Quantization)
	if quant == "" {
		quant = "BF16"
	}
	return d.agrees(*p) && p.GPUs == predicate(spec.GPUs) && strings.EqualFold(p.Engine, spec.Engine) &&
		slices.Equal(p.Unsupported, model.Unsupported) && strings.EqualFold(p.Quantization, quant)
}
