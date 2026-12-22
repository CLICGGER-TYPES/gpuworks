package marketplace

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

func catalogError(err error) error {
	switch {
	case errors.Is(err, errTooFrequent):
		return messages.NewProductError(messages.ErrorTooManyRequests, "too many marketplace requests", nil)
	case errors.Is(err, ErrMismatch), errors.Is(err, ErrInvalid), errors.Is(err, ErrRollback):
		return previewError(ErrUntrusted)
	case errors.Is(err, errPlanMissing):
		return messages.NewProductError(messages.ErrorCommunityNotFound, "plan not found", nil)
	case errors.Is(err, errDelisted):
		return messages.NewProductError(messages.ErrorCommunityDelisted, "distribution stopped", nil)
	case errors.Is(err, errReplaced):
		return messages.NewProductError(messages.ErrorCommunityChanged, "release changed", nil)
	default:
		return previewError(err)
	}
}

// Only for marked, read-only listings. Recheck signatures under the latest
// trust list at the original verification time. Retired keys still fail.
// No other operation, including detail reads, can consume this projection.
func (x snapshot) listing(now time.Time) (planIndex, bool, error) {
	index, err := x.current(now)
	if !errors.Is(err, ErrExpired) {
		return index, false, err
	}
	r, i := x.row("revocations"), x.row("index")
	if r.Revision == 0 || i.Revision == 0 {
		return planIndex{}, false, ErrExpired
	}
	if _, _, err = open(r.SignedBytes, revocationPurpose, x.keys.active(revocationPurpose, r.VerifiedAt)); err != nil {
		return planIndex{}, false, err
	}
	index, err = x.decodeIndex(i.SignedBytes, i.VerifiedAt)
	if err != nil || !x.matches(i, index.head) {
		return planIndex{}, false, ErrUntrusted
	}
	return index, true, nil
}

func (p *Previews) CatalogPage(ctx context.Context, q dto.CommunityCatalogQuery, access dto.CommunityCatalogAccess) (dto.CommunityCatalogPage, error) {
	var page dto.CommunityCatalogPage
	hub, err := p.resolveHub(q.Hub)
	if err != nil {
		return page, catalogError(err)
	}
	q.Hub = hub
	if q.Limit < 1 || q.Limit > 100 || (q.Cursor == "") != (q.IndexRevision == 0) {
		return page, invalidPage()
	}
	if q.Cursor == "" {
		if err = p.syncIfDue(ctx, hub); err != nil {
			if !errors.Is(err, ErrUnavailable) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrExpired) {
				return page, catalogError(err)
			}
			page.SyncFailed = true
		}
	} else {
		p.refresh.mu.Lock()
		if last := p.refresh.hubs[hub]; last != nil {
			page.SyncFailed = last.err != nil
		}
		p.refresh.mu.Unlock()
	}
	x, err := p.catalog.snapshot(ctx, hub)
	if err != nil {
		return page, catalogError(err)
	}
	if x.row("index").Revision == 0 && page.SyncFailed {
		return page, catalogError(ErrUnavailable)
	}
	index, expired, err := x.listing(p.catalog.now())
	if err != nil {
		return page, catalogError(err)
	}
	if q.Cursor != "" && index.Revision != q.IndexRevision {
		return page, catalogChanged()
	}
	verified := x.row("index").VerifiedAt
	page.IndexRevision, page.LastVerifiedAt, page.Expired = index.Revision, &verified, expired
	gpus, err := p.visibleGPUs(ctx, access)
	if err != nil {
		return page, catalogError(err)
	}
	type match struct {
		index int
		fit   dto.CommunityFit
	}
	rows := make([]match, 0)
	membership := sha256.New()
	search := parseCatalogSearch(q.Q)
	target, known := catalogDevice(q.GPU)
	// A detected chip can be newer than the planning catalog. Only use
	// exact names from the caller's visible, schedulable inventory.
	if !known && q.GPU != "" {
		for _, gpu := range gpus {
			if strings.EqualFold(gpu.Name, q.GPU) {
				target, known = gpu, true
				break
			}
		}
	}
	engines := make(map[string]struct{})
	for i, plan := range index.Plans {
		if _, revoked := x.revoked[plan.ReleaseID]; revoked {
			continue
		}
		engines[strings.ToLower(plan.Engine)] = struct{}{}
		if q.ModelKey != "" && q.ModelKey != plan.ModelKey {
			continue
		}
		if q.Source != "" && q.Source != plan.Source || q.Engine != "" && !strings.EqualFold(q.Engine, plan.Engine) {
			continue
		}
		if !search.matches(plan) {
			continue
		}
		if q.GPU != "" && !plan.matchesPlanningGPU(q.GPU, target, known) {
			continue
		}
		fit := plan.clusterFit(gpus)
		if q.CompatibleOnly && fit.State != "match" {
			continue
		}
		rows = append(rows, match{i, fit})
		membership.Write([]byte(plan.ReleaseID))
		membership.Write([]byte{0})
	}
	page.Engines = slices.Sorted(maps.Keys(engines))
	page.Total = len(rows)
	q.IndexRevision = index.Revision
	fingerprint := membership.Sum(nil)
	start, err := p.pageStart(q, fingerprint, page.Total)
	if err != nil {
		return page, err
	}
	end := min(page.Total, start+q.Limit)
	page.Page = start/q.Limit + 1
	// The first page is requested without a cursor.
	if start > q.Limit {
		previous := p.pageCursor(q, fingerprint, start-q.Limit)
		page.PreviousCursor = &previous
	}
	if end < page.Total {
		next := p.pageCursor(q, fingerprint, end)
		page.NextCursor = &next
		last := p.pageCursor(q, fingerprint, (page.Total-1)/q.Limit*q.Limit)
		page.LastCursor = &last
	}
	page.Items = make([]dto.CommunityCatalogItem, 0, end-start)
	for _, row := range rows[start:end] {
		page.Items = append(page.Items, catalogItem(hub, index.Plans[row.index], row.fit))
	}
	copies, err := p.db.CommunityCopies(ctx)
	if err != nil {
		return page, catalogError(err)
	}
	local := make(map[string]marketstate.CommunityCurrent)
	for _, c := range copies {
		if c.HubID == hub {
			local[c.PlanID] = c
		}
	}
	for i := range page.Items {
		row := &page.Items[i]
		if c, ok := local[row.PlanID]; ok {
			attachLocal(row, c, page.Expired || page.SyncFailed)
		}
	}
	if !p.OnlineEnabled() {
		return dto.CommunityCatalogPage{}, catalogError(ErrOffline)
	}
	return page, nil
}

func (p *Previews) visibleGPUs(ctx context.Context, access dto.CommunityCatalogAccess) ([]chipmatch.GPU, error) {
	if !access.Nodes || p.inventory == nil {
		return nil, nil
	}
	return p.inventory.CatalogGPUs(ctx)
}

func catalogChanged() error {
	return messages.NewProductError(messages.ErrorCommunityCatalogChanged, "catalog changed", nil)
}
func invalidPage() error {
	return messages.NewProductError("LIST_PAGE_INVALID", "invalid catalog page", nil)
}

// Bind the offset to both the request and the ordered membership. Withdrawals
// and hardware changes can alter a result set without a new index revision.
func (p *Previews) pageCursor(q dto.CommunityCatalogQuery, fingerprint []byte, offset int) string {
	q.Cursor = ""
	raw := binary.BigEndian.AppendUint64(nil, uint64(offset))
	raw = append(raw, fingerprint...)
	mac := hmac.New(sha256.New, p.key[:])
	mac.Write([]byte("community-catalog-page-v1"))
	mac.Write(raw)
	_ = json.NewEncoder(mac).Encode(q)
	return b64.EncodeToString(mac.Sum(raw))
}

func (p *Previews) pageStart(q dto.CommunityCatalogQuery, fingerprint []byte, total int) (int, error) {
	if q.Cursor == "" {
		return 0, nil
	}
	raw, err := decode64(q.Cursor)
	if err != nil || len(raw) != 8+2*sha256.Size {
		return 0, invalidPage()
	}
	offset := binary.BigEndian.Uint64(raw)
	saved := raw[8 : 8+sha256.Size]
	if offset == 0 || offset%uint64(q.Limit) != 0 || !hmac.Equal([]byte(q.Cursor), []byte(p.pageCursor(q, saved, int(offset)))) {
		return 0, invalidPage()
	}
	if offset >= uint64(total) || !hmac.Equal(saved, fingerprint) {
		return 0, catalogChanged()
	}
	return int(offset), nil
}
