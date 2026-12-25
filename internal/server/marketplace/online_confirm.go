package marketplace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

type onlineLocator struct {
	dto.CommunityRelease
	Resolution string `json:"resolution"`
	Proof      string `json:"proof"`
}

func (ref onlineLocator) binding(account, tenant uint, token string) ticketBinding {
	return ticketBinding{Account: account, Tenant: tenant, Mode: "locator", Resolution: ref.Resolution, Hub: ref.Hub, Plan: ref.PlanID, Release: ref.ReleaseID, FileSHA: digest([]byte(token))}
}

func parseLocator(ticket string) (onlineLocator, string, error) {
	var ref onlineLocator
	prefix, token, ok := strings.Cut(ticket, ".")
	raw, err := decode64(prefix)
	if !ok || len(ticket) > 2048 || err != nil || strictJSON(raw, &ref) != nil || !idPattern.MatchString(ref.Hub) || !idPattern.MatchString(ref.PlanID) || !idPattern.MatchString(ref.ReleaseID) {
		return ref, "", marketstate.ErrPreview
	}
	// A differently spelled locator must not create a second ticket hash.
	canonical, _ := json.Marshal(ref)
	if !bytes.Equal(canonical, raw) {
		return ref, "", marketstate.ErrPreview
	}
	return ref, token, nil
}

// Queue competing confirmations for this plan only. After a wait, look up
// the durable result again before any network I/O. Do not block catalog GC
// or unrelated writers while the Hub is serving an artifact.
func (p *Previews) enterPlan(ctx context.Context, plan string) (func(), error) {
	done := make(chan struct{})
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		prior, busy := p.confirmations.LoadOrStore(plan, done)
		if !busy {
			return func() { p.confirmations.Delete(plan); close(done) }, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-prior.(chan struct{}):
		}
	}
}

func (p *Previews) ConfirmOnline(ctx context.Context, account, tenant uint, access dto.CommunityCatalogAccess, key, etag string, metadata []byte, write sync.Locker) (dto.CommunityImportResult, error) {
	var zero dto.CommunityImportResult
	if !access.Manage || account == 0 || tenant == 0 {
		return zero, messages.NewProductError(messages.ErrorCommunityForbidden, "template management required", nil)
	}
	if !p.OnlineEnabled() {
		return zero, previewError(ErrOffline)
	}
	if p.imports == nil || write == nil {
		return zero, previewError(ErrUnavailable)
	}
	if key == "" {
		return zero, messages.NewProductError(messages.ErrorCommunityKey, "missing idempotency key", nil)
	}
	in, err := importMetadata(metadata)
	if err != nil {
		return zero, err
	}
	locator, token, err := parseLocator(in.PreviewToken)
	if err != nil {
		return zero, previewError(err)
	}
	ref := locator.CommunityRelease
	who := Viewer{Account: account, Tenant: tenant, CanDeploy: access.Deploy}
	attempt := newAttempt(who, ref.Hub, ref.PlanID, key, etag, in, nil)
	leave, err := p.enterPlan(ctx, ref.Hub+"/"+ref.PlanID)
	if err != nil {
		return zero, previewError(err)
	}
	defer leave()
	// A lost HTTP response can be retried after preview expiry or restart.
	saved, err := p.imports.Lookup(ctx, attempt, p.catalog.now().UTC())
	if err != nil {
		return zero, previewError(err)
	}
	if saved != nil {
		if saved.Next != "copies" && !access.Deploy {
			return zero, messages.NewProductError(messages.ErrorCommunityForbidden, "permission changed", nil)
		}
		return dto.CommunityImportResult(*saved), nil
	}
	if _, err = p.ticketDeadline(locator.Proof, locator.binding(account, tenant, token)); err != nil {
		return zero, previewError(err)
	}
	if locator.Resolution != dto.CommunityResolutionCatalog && locator.Resolution != dto.CommunityResolutionRelease {
		return zero, previewError(marketstate.ErrPreview)
	}
	access.Account = account
	checked, err := p.planDetail(ctx, ref, access, releaseOptions{confirmation: locator.Resolution})
	if err != nil {
		return zero, catalogError(err)
	}
	if checked.ResolutionSource != locator.Resolution {
		return zero, previewError(marketstate.ErrPreview)
	}
	if err = checkExpected(checked.previous, in, etag); err != nil {
		return zero, err
	}
	binding := checked.binding(account, tenant, checked.trust)
	expires, err := p.ticketDeadline(token, binding)
	if err != nil {
		return zero, previewError(err)
	}
	// Without the model document the local risks come only with the artifact.
	// verifiedGuard then refuses with the full list, and the caller has to be
	// able to come back with it.
	before := checkRisks
	if !checked.risksComplete {
		before = checkKnownRisks
	}
	if err = before(checked.Risks, in.AcceptedRiskIDs); err != nil {
		return zero, err
	}
	if in.Intent != "import_only" {
		if blockers := onlineBlockers(checked.CommunityPlanDetail); len(blockers) > 0 {
			return zero, messages.NewProductError(messages.ErrorCommunityBlocked, "deployment blocked", map[string]any{"blockers": blockers})
		}
	}
	raw, receipt, err := p.onlineOriginal(ctx, account, checked, expires, in.Intent != "deploy_only")
	if err != nil {
		if checked.ResolutionSource == dto.CommunityResolutionCatalog && (errors.Is(err, errReplaced) || errors.Is(err, errDelisted) || errors.Is(err, errPlanMissing)) {
			p.invalidateCatalog(ref.Hub)
		}
		return zero, catalogError(err)
	}
	result, err := p.saveOnline(ctx, checked, raw, attempt, who, in, binding, expires, write)
	if err != nil {
		return zero, err
	}
	if in.Intent != "deploy_only" && receipt != "" && !result.Reused && checked.previous == nil && p.receipts {
		p.catalog.reportImport(ctx, checked, receipt)
	}
	return dto.CommunityImportResult(result), nil
}

func (p *Previews) onlineOriginal(ctx context.Context, account uint, d checkedRelease, expires time.Time, importing bool) ([]byte, string, error) {
	if d.InstallState == "imported" {
		files, ok := p.imports.(interface{ Received(string) ([]byte, error) })
		if !ok {
			return nil, "", ErrUnavailable
		}
		raw, err := files.Received(d.previous.ReceivedFileSHA)
		return raw, "", err
	}
	if p.catalog.bundle != nil {
		return p.catalog.bundle.artifact(d.ReleaseID, d.Format), "", nil
	}
	// The caller checked that every known risk is accepted. The Hub only
	// knows, and only accepts, the ones it declared.
	raw, receipt, err := p.catalog.acquire(ctx, d, append([]string{}, d.hubRisks...), expires, importing && p.receipts && d.previous == nil)
	if err != nil {
		return nil, "", err
	}
	// A release may have been withdrawn or replaced during the transfer.
	if d.ResolutionSource == dto.CommunityResolutionRelease {
		latest, err := p.catalog.resolveRelease(ctx, d.CommunityRelease, releaseOptions{account: account, confirmation: d.ResolutionSource})
		if err != nil {
			return nil, "", err
		}
		if !latest.trust.sameReleaseTrust(d.trust) || !bytes.Equal(latest.detail.Signed, d.signed) {
			return nil, "", marketstate.ErrConflict
		}
	} else if err = p.refreshCatalog(ctx, d.Hub, refreshNow); err != nil {
		return nil, "", err
	}
	return raw, receipt, nil
}

// Recheck the latest local heads after I/O. A row which arrived since the
// preview can contradict a direct proof, but an older version cannot supply
// hardware claims for the requested release.
func (x snapshot) importPlan(now time.Time, d checkedRelease) (*Plan, error) {
	switch d.ResolutionSource {
	case dto.CommunityResolutionCatalog:
		plan, err := x.selected(now, d.CommunityRelease)
		return &plan, err
	case dto.CommunityResolutionRelease:
		if err := x.checkReleaseTrust(now, d.ReleaseID); err != nil {
			return nil, err
		}
		row, _, err := x.releaseRow(now, d.CommunityRelease)
		if err != nil || row == nil {
			return nil, err
		}
		if row.PublisherID != d.PublisherID || row.Source != d.Source || row.ModelKey != d.ModelKey {
			return nil, ErrMismatch
		}
		if row.ReleaseID == d.ReleaseID {
			return row, nil
		}
		return nil, nil
	default:
		return nil, marketstate.ErrPreview
	}
}

func (p *Previews) saveOnline(ctx context.Context, d checkedRelease, raw []byte, attempt marketstate.Attempt, who Viewer, in dto.CommunityImport, binding ticketBinding, expires time.Time, write sync.Locker) (marketstate.ImportResult, error) {
	var zero marketstate.ImportResult
	s := p.catalog
	x, err := s.snapshot(ctx, d.Hub)
	if err != nil {
		return zero, catalogError(err)
	}
	now := s.now()
	plan, err := x.importPlan(now, d)
	if err != nil {
		return zero, catalogError(err)
	}
	if d.binding(who.Account, who.Tenant, x) != binding {
		return zero, previewError(marketstate.ErrConflict)
	}
	signed, err := x.signedDetail(now, d.PlanID, d.ReleaseID, d.signed)
	if err != nil {
		return zero, catalogError(err)
	}
	expected := d.FileSHA
	if d.InstallState == "imported" {
		expected = d.previous.ReceivedFileSHA
	}
	v, a, err := x.verifyDelivery(now, plan, signed, raw, expected)
	if err != nil {
		return zero, catalogError(err)
	}
	guard, err := p.verifiedGuard(ctx, attempt, who, in, x, v, d.previous, binding, expires)
	if err != nil {
		return zero, err
	}
	write.Lock()
	defer write.Unlock()
	current, err := p.db.CommunityComparison(ctx, d.Hub, d.PlanID, d.ReleaseID, d.ManifestSHA)
	if err != nil {
		return zero, previewError(err)
	}
	if (current == nil) != (d.previous == nil) || current != nil && *current != *d.previous {
		return zero, previewError(marketstate.ErrRevision)
	}
	if !s.allowed() {
		return zero, previewError(ErrOffline)
	}
	if err = ctx.Err(); err != nil {
		return zero, previewError(err)
	}
	result, err := p.imports.Save(ctx, guard, v, a.files, raw, s.now)
	if err != nil {
		return zero, previewError(err)
	}
	return result, nil
}
