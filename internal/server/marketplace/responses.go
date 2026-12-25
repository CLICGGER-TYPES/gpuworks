package marketplace

import (
	"context"
	"errors"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

// OnlineEnabled exposes the same local policy as Browse, without contacting a Hub.
func (p *Previews) OnlineEnabled() bool {
	return p != nil && p.catalog != nil && p.catalog.allowed()
}

func (p *Previews) ListPlans(ctx context.Context, hub, query string) (dto.CommunityPlans, error) {
	hub, catalog, err := p.Plans(ctx, hub, query)
	if err != nil {
		return dto.CommunityPlans{}, previewError(err)
	}
	items := make([]dto.CommunityPlan, 0, len(catalog.Plans))
	for _, p := range catalog.Plans {
		items = append(items, dto.CommunityPlan{
			CommunityRelease: dto.CommunityRelease{Hub: hub, PlanID: p.PlanID, ReleaseID: p.ReleaseID},
			PublisherID:      p.PublisherID, Source: p.Source, Version: p.Version, ModelKey: p.ModelKey, SpecName: p.SpecName, ManifestSHA: p.ManifestSHA, FileSHA: p.FileSHA,
		})
	}
	out := dto.CommunityPlans{List: dto.NewList(items)}
	if !catalog.LastVerifiedAt.IsZero() {
		out.LastVerifiedAt = &catalog.LastVerifiedAt
	}

	return out, nil
}

func (p *Previews) PreviewFile(ctx context.Context, account, tenant uint, canDeploy bool, raw []byte) (dto.CommunityPreview, int64, error) {
	review, err := p.Offline(ctx, Viewer{Account: account, Tenant: tenant, CanDeploy: canDeploy}, raw)
	if err != nil {
		return dto.CommunityPreview{}, 0, previewError(err)
	}
	return communityPreviewDTO(review), review.Revision, nil
}

// ReadOriginal uses the installed copy's pinned hub, even after switching
// repositories. It never queries inventory or issues an import ticket.
func (p *Previews) ReadOriginal(ctx context.Context, copy *dto.CommunityCopy, raw []byte) error {
	if copy == nil || copy.Hub == "" {
		return previewError(ErrInvalid)
	}
	x, v, err := p.catalog.inspectOffline(ctx, copy.Hub, raw)
	if err != nil {
		return previewError(err)
	}
	fields := communityPreviewDTO(v.filePreview())
	if fields.CommunityPlan != copy.CommunityPlan {
		return previewError(marketstate.ErrConflict)
	}
	current, err := p.db.CommunityComparison(ctx, copy.Hub, copy.PlanID, copy.ReleaseID, copy.ManifestSHA)
	if err != nil {
		return previewError(err)
	}
	if current == nil || current.CopyID != copy.CopyID || current.Revision != copy.Revision ||
		current.ReleaseID != copy.ReleaseID || current.ManifestSHA != copy.ManifestSHA || current.ReceivedFileSHA != copy.FileSHA {
		return previewError(marketstate.ErrConflict)
	}
	if _, err := p.recheckFile(ctx, x, v); err != nil {
		return previewError(err)
	}
	copy.Files, copy.Risks, copy.YAML, copy.Image, copy.Weights = fields.Files, fields.Risks, fields.YAML, fields.Image, fields.Weights
	return nil
}

func communityPreviewDTO(p Preview) dto.CommunityPreview {
	m := p.Manifest
	out := dto.CommunityPreview{
		CommunityPlan: dto.CommunityPlan{
			CommunityRelease: dto.CommunityRelease{Hub: m.HubID, PlanID: m.PlanID, ReleaseID: m.ReleaseID},
			PublisherID:      m.PublisherID, Source: m.Source, ModelKey: m.ModelKey, SpecName: m.SpecName, Version: m.Version, FileSHA: p.FileSHA, ManifestSHA: p.ManifestSHA,
		},
		YAML: p.YAML, Format: p.Format, Image: p.Image, Weights: p.Weights, RevocationsStale: p.Verification.Stale,
		PreviewToken: p.Token, ExpiresAt: p.ExpiresAt.UTC(), ExpectedLocalReleaseID: p.ExpectedRelease,
		Risks: []dto.CommunityRisk{}, Diff: []dto.CommunityDifference{}, Files: []dto.CommunityFile{},
		Blockers: p.Blockers, CanImport: true, CanDeploy: len(p.Blockers) == 0,
	}
	if !p.Verification.LastVerifiedAt.IsZero() {
		out.LastVerifiedAt = &p.Verification.LastVerifiedAt
	}
	for _, f := range m.Files {
		out.Files = append(out.Files, dto.CommunityFile{Path: f.Path, SHA256: f.SHA256, Size: f.Size})
	}
	for _, risk := range p.Risks {
		out.Risks = append(out.Risks, dto.CommunityRisk{ID: risk.ID, Level: risk.Level, Code: risk.Code, FieldPath: risk.Field, Value: risk.Value})
	}
	for _, d := range p.Diff {
		out.Diff = append(out.Diff, dto.CommunityDifference{Field: d.Field, From: d.From, To: d.To})
	}
	return out
}

func previewError(err error) error {
	var refusal *messages.Refusal
	var product *messages.ProductError
	if errors.As(err, &refusal) || (errors.As(err, &product) && product.Code() == messages.ErrorClusterWriteOutcomeUnknown) {
		return err
	}
	if ic.KindOf(err) == ic.KindInvalid {
		return err
	}
	switch {
	case errors.Is(err, marketstate.ErrRevision):
		return messages.NewProductError(messages.ErrorCommunityRevision, "copy revision changed", nil)
	case errors.Is(err, marketstate.ErrPreview):
		return messages.NewProductError(messages.ErrorCommunityPreview, "invalid preview", nil)
	case errors.Is(err, marketstate.ErrConsumed):
		return messages.NewProductError(messages.ErrorCommunityConsumed, "preview already used", nil)
	case errors.Is(err, marketstate.ErrIdempotency):
		return messages.NewProductError(messages.ErrorCommunityIdempotency, "idempotency conflict", nil)
	case errors.Is(err, ErrOffline):
		return messages.NewProductError(messages.ErrorCommunityOffline, "online marketplace access disabled", nil)
	case errors.Is(err, ErrHub), errors.Is(err, ErrUntrusted):
		return messages.NewProductError(messages.ErrorCommunityUntrusted, "untrusted source or signature", nil)
	case errors.Is(err, ErrExpired):
		return messages.NewProductError(messages.ErrorCommunityExpired, "verification data expired", nil)
	case errors.Is(err, ErrRevoked):
		return messages.NewProductError(messages.ErrorCommunityRevoked, "release revoked", nil)
	case errors.Is(err, ErrInvalid), errors.Is(err, ErrArtifact), errors.Is(err, ErrMismatch):
		return messages.NewProductError(messages.ErrorCommunityInvalid, "invalid signed file", nil)
	case errors.Is(err, marketstate.ErrConflict):
		return messages.NewProductError(messages.ErrorCommunityChanged, "local catalog changed", nil)
	default:
		return messages.NewProductError(messages.ErrorCommunityUnavailable, "template marketplace unavailable", nil)
	}
}

// AnnotateCopies reads local, authenticated heads once per Hub. A missing
// index must not hide installed originals or imply an available upgrade.
func (p *Previews) AnnotateCopies(ctx context.Context, items []dto.CommunityCopy) {
	groups := map[string][]*dto.CommunityCopy{}
	for i := range items {
		groups[items[i].Hub] = append(groups[items[i].Hub], &items[i])
	}
	for hub, rows := range groups {
		x, err := p.catalog.snapshot(ctx, hub)
		if err != nil {
			continue
		}
		plans := map[string]Plan{}
		if p.OnlineEnabled() && (p.activeHub == "" || p.activeHub == hub) {
			if index, err := x.current(p.catalog.now()); err == nil {
				for _, plan := range index.Plans {
					plans[plan.PlanID] = plan
				}
			}
		}
		for _, item := range rows {
			_, item.Revoked = x.revoked[item.ReleaseID]
			if item.Revoked {
				item.CanDeploy = false
			}
			candidate, ok := plans[item.PlanID]
			_, withdrawn := x.revoked[candidate.ReleaseID]
			if ok && !withdrawn && candidate.ModelKey == item.ModelKey && candidate.PublisherID == item.PublisherID && candidate.Source == item.Source && candidate.ReleaseID != item.ReleaseID {
				item.Update = &dto.CommunityUpdate{ReleaseID: candidate.ReleaseID, Version: candidate.Version}
			}
		}
	}
}
