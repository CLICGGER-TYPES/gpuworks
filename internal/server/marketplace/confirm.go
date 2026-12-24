package marketplace

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"time"
	"unicode/utf8"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

// ImportStore joins immutable file publication to the tenant transaction.
// The API serializes this path with other catalog writers and package GC.
type ImportStore interface {
	Lookup(context.Context, marketstate.Attempt, time.Time) (*marketstate.ImportResult, error)
	Save(context.Context, marketstate.ImportGuard, Verified, fs.FS, []byte, func() time.Time) (marketstate.ImportResult, error)
}

// Parse only the four contract fields. A missing expected_local_release_id
// cannot silently mean null. Reject duplicate names, case aliases and null lists.
func importMetadata(data []byte) (dto.CommunityImport, error) {
	var in dto.CommunityImport
	invalid := messages.NewProductError(messages.ErrorCommunityRequest, "invalid import metadata", nil)
	d := json.NewDecoder(bytes.NewReader(data))
	if start, err := d.Token(); err != nil || start != json.Delim('{') || !utf8.Valid(data) {
		return in, invalid
	}
	fields := map[string]any{
		"preview_token": &in.PreviewToken, "intent": &in.Intent,
		"expected_local_release_id": &in.ExpectedLocalReleaseID,
		"accepted_risk_ids":         &in.AcceptedRiskIDs,
	}
	for d.More() {
		key, err := d.Token()
		name, _ := key.(string)
		dst, ok := fields[name]
		if err != nil || !ok || d.Decode(dst) != nil {
			return in, invalid
		}
		delete(fields, name)
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') || len(fields) != 0 {
		return in, invalid
	}
	if _, err := d.Token(); err != io.EOF || in.PreviewToken == "" || in.AcceptedRiskIDs == nil ||
		(in.Intent != "import_only" && in.Intent != "configure" && in.Intent != "deploy_only") ||
		(in.ExpectedLocalReleaseID != nil && !idPattern.MatchString(*in.ExpectedLocalReleaseID)) {
		return in, invalid
	}
	slices.Sort(in.AcceptedRiskIDs)
	return in, nil
}

func newAttempt(who Viewer, hub, plan, key, etag string, in dto.CommunityImport, raw []byte) marketstate.Attempt {
	// Canonical metadata and exact file bytes, independent of the multipart
	// boundary, filename, JSON field order and order of acknowledgements.
	request, _ := json.Marshal(struct {
		Input            dto.CommunityImport
		IfMatch, FileSHA string
	}{in, etag, digest(raw)})
	return marketstate.Attempt{Tenant: who.Tenant, Account: who.Account, HubID: hub, PlanID: plan,
		Key: key, RequestSHA: digest(request), TicketHash: digest([]byte(in.PreviewToken))}
}

func (p *Previews) ConfirmFile(ctx context.Context, account, tenant uint, canDeploy bool, key, etag string, metadata, raw []byte) (dto.CommunityImportResult, error) {
	var zero dto.CommunityImportResult
	if p.imports == nil || account == 0 || tenant == 0 {
		return zero, previewError(ErrUnavailable)
	}
	in, err := importMetadata(metadata)
	if err != nil {
		return zero, err
	}
	a, err := splitArtifact(raw)
	if err != nil {
		return zero, previewError(err)
	}
	hub, plan, err := a.locator()
	if err != nil {
		return zero, previewError(err)
	}
	if p.activeHub != "" && hub != p.activeHub {
		return zero, previewError(ErrHub)
	}
	who := Viewer{Account: account, Tenant: tenant, CanDeploy: canDeploy}
	attempt := newAttempt(who, hub, plan, key, etag, in, raw)
	saved, err := p.imports.Lookup(ctx, attempt, p.catalog.now().UTC())
	if err != nil {
		return zero, previewError(err)
	}
	if saved != nil {
		if saved.Next != "copies" && !canDeploy {
			return zero, messages.NewProductError(messages.ErrorCommunityForbidden, "permission changed", nil)
		}
		return dto.CommunityImportResult(*saved), nil
	}
	x, v, err := p.catalog.inspectArtifact(ctx, hub, a, raw)
	if err != nil {
		return zero, previewError(err)
	}
	guard, err := p.authorizeImport(ctx, attempt, who, in, etag, x, v)
	if err != nil {
		return zero, err
	}
	result, err := p.imports.Save(ctx, guard, v, a.files, raw, p.catalog.now)
	if err != nil {
		return zero, previewError(err)
	}
	return dto.CommunityImportResult(result), nil
}

func (p *Previews) authorizeImport(ctx context.Context, attempt marketstate.Attempt, who Viewer, in dto.CommunityImport, etag string, x snapshot, v Verified) (marketstate.ImportGuard, error) {
	var guard marketstate.ImportGuard
	m := v.Manifest
	current, err := p.db.CommunityComparison(ctx, m.HubID, m.PlanID, m.ReleaseID, v.ManifestSHA)
	if err != nil {
		return guard, previewError(err)
	}
	if err := checkExpected(current, in, etag); err != nil {
		return guard, err
	}
	now := p.catalog.now()
	binding := bindOffline(who, v, current, x.status(now))
	expiry, err := p.ticketDeadline(in.PreviewToken, binding)
	if err != nil {
		return guard, previewError(err)
	}
	return p.verifiedGuard(ctx, attempt, who, in, x, v, current, binding, expiry)
}

func checkExpected(current *marketstate.CommunityComparison, in dto.CommunityImport, etag string) error {
	if current == nil {
		if in.ExpectedLocalReleaseID != nil || etag != "" {
			return previewError(marketstate.ErrRevision)
		}
	} else if in.ExpectedLocalReleaseID == nil || *in.ExpectedLocalReleaseID != current.ReleaseID || etag != fmt.Sprintf(`"%d"`, current.Revision) {
		return previewError(marketstate.ErrRevision)
	}
	return nil
}

// checkRisks requires accepted to be exactly the high risks of risks.
func checkRisks(risks []dto.CommunityRisk, accepted []string) error {
	high, required := highRisks(risks)
	if slices.Equal(required, accepted) {
		return nil
	}
	return risksRequired(high, required)
}

// checkKnownRisks requires accepted to hold every high risk of risks, which
// are not all of them: what else it holds is for checkRisks to judge on the
// artifact.
func checkKnownRisks(risks []dto.CommunityRisk, accepted []string) error {
	high, required := highRisks(risks)
	for _, id := range required {
		if !slices.Contains(accepted, id) {
			return risksRequired(high, required)
		}
	}
	return nil
}

// highRisks are the risks a person has to accept, and their sorted IDs.
func highRisks(risks []dto.CommunityRisk) (high []dto.CommunityRisk, ids []string) {
	high, ids = []dto.CommunityRisk{}, []string{}
	for _, risk := range risks {
		if risk.Level == "high" {
			high, ids = append(high, risk), append(ids, risk.ID)
		}
	}
	slices.Sort(ids)
	return high, ids
}

// risksRequired carries the risks themselves besides their IDs: the caller
// may not have been able to see all of them before, and nobody accepts an ID.
func risksRequired(high []dto.CommunityRisk, ids []string) error {
	return messages.NewProductError(messages.ErrorCommunityRisks, "risk acknowledgement required", map[string]any{"required_risk_ids": ids, "risks": high})
}

// installable refuses to add a release whose docker args no import may state.
// One that is installed already stays usable.
func installable(v Verified, current *marketstate.CommunityComparison) error {
	if current != nil && current.ReleaseID == v.Manifest.ReleaseID {
		return nil
	}
	return ic.ValidateWrittenDockerArgs(v.Catalog)
}

// Both transports pass through the same final authorization on verified bytes.
func (p *Previews) verifiedGuard(ctx context.Context, attempt marketstate.Attempt, who Viewer, in dto.CommunityImport, x snapshot, v Verified, current *marketstate.CommunityComparison, binding ticketBinding, expiry time.Time) (marketstate.ImportGuard, error) {
	var guard marketstate.ImportGuard
	now := p.catalog.now()
	if !now.Before(expiry) {
		return guard, previewError(marketstate.ErrPreview)
	}
	// Staging can span the release signer's validity boundary. Commit must
	// occur before the earliest of those deadlines under the same heads.
	if x.keys.active(releasePurpose, now)[v.KeyID] == nil {
		return guard, previewError(ErrExpired)
	}
	for _, k := range x.keys.Keys {
		if k.ID == v.KeyID && k.ExpiresAt.Before(expiry) {
			expiry = k.ExpiresAt
		}
	}
	if x.keys.ExpiresAt.Before(expiry) {
		expiry = x.keys.ExpiresAt
	}
	if err := installable(v, current); err != nil {
		return guard, err
	}
	risks := make([]dto.CommunityRisk, 0, len(v.Risks))
	for _, risk := range v.Risks {
		risks = append(risks, communityRisk(risk))
	}
	if err := checkRisks(risks, in.AcceptedRiskIDs); err != nil {
		return guard, err
	}
	next := "copies"
	if in.Intent != "import_only" {
		blockers, err := p.blockers(ctx, v.Catalog.Models[0], who.CanDeploy)
		if err != nil {
			return guard, previewError(err)
		}
		if len(blockers) > 0 {
			return guard, messages.NewProductError(messages.ErrorCommunityBlocked, "deployment blocked", map[string]any{"blockers": blockers})
		}
		next = in.Intent
	}
	var trust marketstate.TrustPath
	switch {
	case binding.Mode == "offline" && binding.Resolution == "":
		trust = marketstate.LocalTrust
	case binding.Mode == "online" && binding.Resolution == dto.CommunityResolutionCatalog:
		trust = marketstate.CatalogTrust
	case binding.Mode == "online" && binding.Resolution == dto.CommunityResolutionRelease && next == "copies":
		trust = marketstate.ReleaseTrust
	default:
		return guard, previewError(marketstate.ErrPreview)
	}
	target := marketstate.Binding{HubID: binding.Hub, ReleaseID: binding.Release, ManifestSHA: binding.ManifestSHA}
	guard = marketstate.ImportGuard{Attempt: attempt, Trust: trust, Target: target, CopyID: binding.Copy, PreviousRelease: binding.Previous,
		Revision: binding.Revision, Streams: x.rows, Next: next, ExpiresAt: expiry}
	if current != nil {
		guard.PreviousPublisherKind = current.PublisherKind
	}
	return guard, nil
}
