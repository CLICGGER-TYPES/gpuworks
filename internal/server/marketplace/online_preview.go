package marketplace

import (
	"context"
	"encoding/json"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// PreviewOnline resolves an explicit locator again, independently of what
// the browser previously displayed. It uses metadata reads only.
func (p *Previews) PreviewOnline(ctx context.Context, account, tenant uint, ref dto.CommunityRelease, access dto.CommunityCatalogAccess) (dto.CommunityPreview, int64, error) {
	var empty dto.CommunityPreview
	if !access.Manage || account == 0 || tenant == 0 {
		return empty, 0, messages.NewProductError(messages.ErrorCommunityForbidden, "template management required", nil)
	}
	if !idPattern.MatchString(ref.Hub) || !idPattern.MatchString(ref.PlanID) || !idPattern.MatchString(ref.ReleaseID) {
		return empty, 0, messages.NewProductError(messages.ErrorCommunityRequest, "invalid release locator", nil)
	}
	access.Account = account
	checked, err := p.planDetail(ctx, ref, access, releaseOptions{})
	if err != nil {
		return empty, 0, catalogError(err)
	}
	if err := ctx.Err(); err != nil {
		return empty, 0, catalogError(err)
	}
	now := p.catalog.now()
	expires, err := checked.previewDeadline(now)
	if err != nil {
		return empty, 0, catalogError(err)
	}
	detail := checked.CommunityPlanDetail
	blockers := onlineBlockers(detail)
	out := dto.CommunityPreview{
		CommunityPlan: detail.CommunityPlan, Format: detail.Format, Image: detail.Image, Weights: detail.Weights, Files: detail.Files,
		LastVerifiedAt: detail.LastVerifiedAt, ExpiresAt: expires, Diff: detail.Diff, Risks: detail.Risks, Blockers: blockers,
		ResolutionSource: detail.ResolutionSource, CanImport: true, CanDeploy: len(blockers) == 0,
	}
	if detail.Local != nil {
		out.ExpectedLocalReleaseID = &detail.Local.ReleaseID
	}
	binding := checked.binding(account, tenant, checked.trust)
	// Authenticate the caller and locator locally before using them for
	// network access. The inner ticket then verifies the freshly read facts.
	token := p.issue(binding, expires)
	loc := onlineLocator{CommunityRelease: ref, Resolution: binding.Resolution}
	loc.Proof = p.issue(loc.binding(account, tenant, token), expires)
	locator, _ := json.Marshal(loc)
	out.PreviewToken = b64.EncodeToString(locator) + "." + token
	return out, binding.Revision, nil
}

// Only the streams used for this proof constrain its lifetime. In particular
// a missing or expired index is not evidence for a release-only review.
func (d checkedRelease) previewDeadline(now time.Time) (time.Time, error) {
	expiry := now.UTC().Add(5 * time.Minute)
	capAt := func(end time.Time) {
		if end.Before(expiry) {
			expiry = end
		}
	}
	x := d.trust
	capAt(x.row("keys").ExpiresAt)
	capAt(x.row("revocations").ExpiresAt)
	// The envelopes have already been verified. Limit the ticket to the
	// actual signing keys, including during overlapping key rotations.
	docs := [][]byte{d.signed}
	switch d.ResolutionSource {
	case dto.CommunityResolutionCatalog:
		index := x.row("index")
		capAt(index.ExpiresAt)
		docs = append(docs, index.SignedBytes)
	case dto.CommunityResolutionRelease:
	default:
		return time.Time{}, ErrUntrusted
	}
	signers := map[string]bool{x.revocationSigner: true}
	for _, raw := range docs {
		var signer struct {
			ID string `json:"key_id"`
		}
		if json.Unmarshal(raw, &signer) != nil || signer.ID == "" {
			return time.Time{}, ErrUntrusted
		}
		signers[signer.ID] = true
	}
	for _, key := range x.keys.Keys {
		if signers[key.ID] {
			capAt(key.ExpiresAt)
			delete(signers, key.ID)
		}
	}
	expiry = expiry.UTC().Truncate(time.Second)
	if len(signers) != 0 || !now.Before(expiry) || x.status(now).Stale {
		return time.Time{}, ErrExpired
	}
	return expiry, nil
}

func (d checkedRelease) binding(account, tenant uint, x snapshot) ticketBinding {
	risks, _ := json.Marshal(d.Risks)
	comparison, _ := json.Marshal(struct {
		Diff                   []dto.CommunityDifference
		Image, Weights, Script string
		Args                   []string
	}{d.Diff, d.Image, d.Weights, d.PreStartScript, d.Args})
	b := ticketBinding{Account: account, Tenant: tenant, Mode: "online", Hub: d.Hub, Plan: d.PlanID, Release: d.ReleaseID,
		Publisher: d.PublisherID, Source: d.Source, FileSHA: d.FileSHA, ManifestSHA: d.ManifestSHA, Risks: digest(risks), Comparison: digest(comparison),
		Resolution: d.ResolutionSource, DetailSHA: digest(d.signed), StreamDigests: x.digests(),
		Keys: x.row("keys").Revision, Revocations: x.row("revocations").Revision}
	if d.ResolutionSource == dto.CommunityResolutionCatalog {
		b.Index = x.row("index").Revision
	} else {
		b.StreamDigests[2] = ""
	}
	if d.Local != nil {
		b.Copy, b.Previous, b.Revision = d.Local.CopyID, d.Local.ReleaseID, d.Local.Revision
	}
	return b
}

// Unknown requirements cannot authorize configuration. Keep them distinct
// from observed hardware or dependency failures, including for restricted users.
func onlineBlockers(d dto.CommunityPlanDetail) []string {
	c := d.Checks
	out := []string{}
	unknown, hardware := false, false
	for _, fit := range []dto.CommunityFit{d.GPUMatch, c.CardCount, c.VRAM} {
		switch fit.State {
		case "match":
		case "mismatch":
			hardware = true
		default:
			unknown = true
		}
	}
	if hardware {
		out = append(out, messages.ErrorCommunityHardware)
	}
	for _, fit := range []dto.CommunityFit{c.Image, c.Weights, c.Placement, c.DeploymentPermission} {
		switch fit.State {
		case "match":
		case "mismatch":
			out = append(out, fit.Code)
		default:
			unknown = true
		}
	}
	if unknown {
		out = append(out, "REQUIREMENT_UNKNOWN")
	}
	return out
}
