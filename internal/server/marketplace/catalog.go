package marketplace

import (
	"context"
	"time"

	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

// Plan carries only the current version and summary. Matching is local,
// including model-level denial rules. No reported hardware enters a URL.
type Plan struct {
	PlanID        string              `json:"plan_id"`
	PublisherID   string              `json:"publisher_id"`
	Source        string              `json:"source"`
	ReleaseID     string              `json:"release_id"`
	Version       string              `json:"version"`
	ModelKey      string              `json:"model_key"`
	SpecName      string              `json:"spec_name"`
	ConfigSHA     string              `json:"config_sha"`
	ManifestSHA   string              `json:"manifest_sha"`
	FileSHA       string              `json:"file_sha"`
	Format        string              `json:"format"`
	Size          int64               `json:"size"`
	TitleZH       string              `json:"title_zh"`
	TitleEN       string              `json:"title_en"`
	Engine        string              `json:"engine"`
	Quantization  string              `json:"quantization"`
	GPUs          chipmatch.Predicate `json:"gpus"`
	Unsupported   []ic.UnsupportedGPU `json:"unsupported,omitempty"`
	RiskCount     int                 `json:"risk_count"`
	HighRiskCount int                 `json:"high_risk_count"`
	Recommended   bool                `json:"recommended"`
}

func (p Plan) identity(hub string) officialspec.Manifest {
	return officialspec.Manifest{HubID: hub, PublisherID: p.PublisherID, Source: p.Source, PlanID: p.PlanID, ReleaseID: p.ReleaseID,
		Version: p.Version, ModelKey: p.ModelKey, SpecName: p.SpecName, ConfigSHA: p.ConfigSHA}
}

func (p Plan) matches(gpu chipmatch.GPU) bool {
	spec := chipmatch.Spec{Name: p.SpecName, GPUs: p.GPUs, Quantization: p.Quantization}
	var deny []chipmatch.Unsupported
	for _, u := range p.Unsupported {
		deny = append(deny, chipmatch.Unsupported{GPUs: predicate(u.GPUs), Quantization: u.Quantization, Reason: u.Reason})
	}
	return chipmatch.ValidateSpec(gpu, spec, deny) == nil
}

func predicate(g ic.GPUSelector) chipmatch.Predicate {
	return chipmatch.Predicate{Vendor: g.Vendor, Name: g.Name, CC: g.CC, ArchID: g.ArchID}
}

type planIndex struct {
	head
	Plans []Plan `json:"plans"`
}

func validFile(sha, format string, size int64) bool {
	return validDigest(sha) && (format == "yaml" || format == "tar.gz") && size > 0 && size <= MaxArtifactBytes
}

func (x snapshot) decodeIndex(raw []byte, now time.Time) (planIndex, error) {
	var index planIndex
	_, payload, err := open(raw, indexPurpose, x.keys.active(indexPurpose, now))
	if err != nil {
		return index, err
	}
	if strictJSON(payload, &index) != nil || index.HubID != x.hub.ID || index.Plans == nil {
		return index, ErrInvalid
	}
	plans, ids := map[string]bool{}, map[string]bool{}
	for _, p := range index.Plans {
		if p.Source == "official" && len(x.hub.Official) == 0 {
			return index, ErrUntrusted
		}
		if plans[p.PlanID] || ids[p.ReleaseID] || !validIdentity(x.hub.ID, p.identity(x.hub.ID)) || !validDigest(p.ManifestSHA) ||
			!validFile(p.FileSHA, p.Format, p.Size) ||
			p.GPUs.Vendor == "" || p.Engine == "" || p.Quantization == "" || p.HighRiskCount < 0 || p.RiskCount < p.HighRiskCount {
			return index, ErrInvalid
		}
		plans[p.PlanID], ids[p.ReleaseID] = true, true
	}
	return index, nil
}

func (x snapshot) verifyWithdrawals(now time.Time) error {
	r := x.row("revocations")
	if r.Revision == 0 {
		return ErrUnavailable
	}
	if !now.Before(r.ExpiresAt) {
		return ErrExpired
	}
	_, _, err := open(r.SignedBytes, revocationPurpose, x.keys.active(revocationPurpose, now))
	return err
}

// For online actions recheck validity against the latest trusted key list.
// Rotated keys must not leave their previous index usable indefinitely.
func (x snapshot) current(now time.Time) (planIndex, error) {
	if err := x.trusted(now); err != nil {
		return planIndex{}, err
	}
	i := x.row("index")
	if i.Revision == 0 {
		return planIndex{}, ErrUnavailable
	}
	if !now.Before(i.ExpiresAt) {
		return planIndex{}, ErrExpired
	}
	if err := x.verifyWithdrawals(now); err != nil {
		return planIndex{}, err
	}
	index, err := x.decodeIndex(i.SignedBytes, now)
	if err != nil {
		return planIndex{}, err
	}
	if !x.matches(i, index.head) {
		return planIndex{}, ErrMismatch
	}
	return index, nil
}

type Catalog struct {
	Plans          []Plan
	LastVerifiedAt time.Time
	Verification   Verification
}

func (s *Service) Browse(ctx context.Context, hub, query string, gpu *chipmatch.GPU) (Catalog, error) {
	if !s.allowed() {
		return Catalog{}, ErrOffline
	}
	x, err := s.snapshot(ctx, hub)
	if err != nil {
		return Catalog{}, err
	}
	now := s.now()
	index, err := x.current(now)
	if err != nil {
		return Catalog{}, err
	}
	result := Catalog{Plans: []Plan{}, LastVerifiedAt: x.row("index").VerifiedAt, Verification: x.status(now)}
	search := parseCatalogSearch(query)
	for _, p := range index.Plans {
		if _, revoked := x.revoked[p.ReleaseID]; revoked {
			continue
		}
		if !search.matches(p) {
			continue
		}
		if gpu == nil || p.matches(*gpu) {
			result.Plans = append(result.Plans, p)
		}
	}
	return result, nil
}

type Impact struct {
	Verification              Verification
	Versions                  []marketstate.InstalledVersion
	PrivateIDs, DeploymentIDs []uint
}

// ReferenceReader is bound to the caller's tenant by the API layer.
type ReferenceReader interface {
	CommunityReferences(context.Context, uint, []uint) ([]uint, []uint, error)
}

// Impact includes old installed releases even when the catalog is offline
// or expired. Only report private and deployment references for this owner.
func (s *Service) Impact(ctx context.Context, hub string, tenant ReferenceReader, owner uint) (Impact, error) {
	if tenant == nil || owner == 0 {
		return Impact{}, ErrInvalid
	}
	x, err := s.snapshot(ctx, hub)
	if err != nil {
		return Impact{}, err
	}
	result := Impact{Verification: x.status(s.now())}
	versions, err := s.db.CommunityInstalled(ctx, hub)
	if err != nil {
		return Impact{}, err
	}
	var ids []uint
	for _, v := range versions {
		if _, ok := x.revoked[v.ReleaseID]; ok {
			result.Versions = append(result.Versions, v)
			ids = append(ids, v.ID)
		}
	}
	result.PrivateIDs, result.DeploymentIDs, err = tenant.CommunityReferences(ctx, owner, ids)
	if err != nil {
		return Impact{}, err
	}
	return result, nil
}
