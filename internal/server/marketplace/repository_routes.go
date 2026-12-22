package marketplace

import (
	"context"
	"net/http"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
)

// Check the generation even for requests issued by background refreshes and
// receipt jobs. Redirects are independently refused by the Hub HTTP client.
type sourceTransport struct {
	repository *Repository
	view       *sourceView
	next       http.RoundTripper
}

func (t sourceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.repository.sends.RLock()
	defer t.repository.sends.RUnlock()
	if t.repository.current.Load() != t.view {
		return nil, ErrOffline
	}
	return t.next.RoundTrip(req)
}

// RunCatalogSync sleeps without a timer or a client when networking is off.
func (r *Repository) RunCatalogSync(ctx context.Context) {
	for ctx.Err() == nil {
		v := r.current.Load()
		var cancel context.CancelFunc
		var done chan struct{}
		if v.config.Enabled && !v.pending {
			var child context.Context
			child, cancel = context.WithCancel(ctx)
			done = make(chan struct{})
			go func() { defer close(done); v.preview.runCatalogSync(child, time.Minute) }()
		}
		select {
		case <-ctx.Done():
		case <-v.changed:
		}
		if cancel != nil {
			cancel()
			<-done
		}
	}
}

// LocalCatalog distinguishes a browseable, network-free snapshot from a live
// source. Only the latter accepts market links.
func (r *Repository) LocalCatalog() bool { return r.current.Load().preview.catalog.bundle != nil }

func (r *Repository) OnlineEnabled() bool { return r.current.Load().config.Enabled }
func (r *Repository) ResolveLink(raw []byte) (dto.CommunityRelease, error) {
	return r.current.Load().preview.ResolveLink(raw)
}
func (r *Repository) AnnotateCopies(ctx context.Context, items []dto.CommunityCopy) {
	r.current.Load().preview.AnnotateCopies(ctx, items)
}
func (r *Repository) ReadOriginal(ctx context.Context, copy *dto.CommunityCopy, raw []byte) error {
	return r.current.Load().preview.ReadOriginal(ctx, copy, raw)
}
func (r *Repository) VerifyDeployment(ctx context.Context, in deployment.ReviewRequest) (deployment.Review, error) {
	return r.current.Load().preview.VerifyDeployment(ctx, in)
}
func (r *Repository) CatalogPage(ctx context.Context, q dto.CommunityCatalogQuery, a dto.CommunityCatalogAccess) (dto.CommunityCatalogPage, error) {
	p, err := r.onlinePreview(ctx, q.Hub)
	if err != nil {
		return dto.CommunityCatalogPage{}, err
	}
	return p.CatalogPage(ctx, q, a)
}
func (r *Repository) ListPlans(ctx context.Context, hub, query string) (dto.CommunityPlans, error) {
	p, err := r.onlinePreview(ctx, hub)
	if err != nil {
		return dto.CommunityPlans{}, err
	}
	return p.ListPlans(ctx, hub, query)
}
func (r *Repository) PlanDetail(ctx context.Context, ref dto.CommunityRelease, a dto.CommunityCatalogAccess) (dto.CommunityResolvedDetail, error) {
	p, err := r.onlinePreview(ctx, ref.Hub)
	if err != nil {
		return nil, err
	}
	return p.PlanDetail(ctx, ref, a)
}
func (r *Repository) PreviewOnline(ctx context.Context, account, tenant uint, ref dto.CommunityRelease, a dto.CommunityCatalogAccess) (dto.CommunityPreview, int64, error) {
	p, err := r.onlinePreview(ctx, ref.Hub)
	if err != nil {
		return dto.CommunityPreview{}, 0, err
	}
	return p.PreviewOnline(ctx, account, tenant, ref, a)
}
func (r *Repository) PreviewFile(ctx context.Context, account, tenant uint, deploy bool, data []byte) (dto.CommunityPreview, int64, error) {
	return r.current.Load().preview.PreviewFile(ctx, account, tenant, deploy, data)
}
func (r *Repository) ConfirmOnline(ctx context.Context, account, tenant uint, a dto.CommunityCatalogAccess, key, etag string, metadata []byte, write sync.Locker) (dto.CommunityImportResult, error) {
	return r.current.Load().preview.ConfirmOnline(ctx, account, tenant, a, key, etag, metadata, write)
}
func (r *Repository) ConfirmFile(ctx context.Context, account, tenant uint, deploy bool, key, etag string, metadata, data []byte) (dto.CommunityImportResult, error) {
	return r.current.Load().preview.ConfirmFile(ctx, account, tenant, deploy, key, etag, metadata, data)
}
