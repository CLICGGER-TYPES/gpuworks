package marketplace

import (
	"context"
	"errors"
	"io/fs"
	"math/rand/v2"
	"path/filepath"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/outbound"
)

// OpenConfigured starts offline. Only an operator-provisioned opt-in for the
// trusted alias can enable outbound traffic. A cluster generation never writes
// stream state here. Invalid online config leaves the offline service usable.
func OpenConfigured(ctx context.Context, db PreviewStore, inventory Inventory, opts OfflineConfig, transport *outbound.SafeTransport) (*Previews, error) {
	p, err := OpenOffline(ctx, db, inventory, opts)
	if err != nil || p == nil || opts.ReadOnly {
		return p, err
	}
	raw, err := readMaterial(filepath.Join(opts.Directory, "online.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	var cfg struct {
		Enabled      bool    `json:"enabled"`
		Receipts     bool    `json:"import_receipts"`
		Hub          string  `json:"hub_id"`
		Endpoint     string  `json:"endpoint"`
		MarketOrigin *string `json:"market_origin"`
	}
	if strictJSON(raw, &cfg) != nil {
		return p, ErrHub
	}
	if !cfg.Enabled {
		return p, nil
	}
	hub, ok := p.catalog.hubs[cfg.Hub]
	if !ok || cfg.Endpoint == "" || transport == nil {
		return p, ErrHub
	}
	origin := cfg.Endpoint
	if cfg.MarketOrigin != nil {
		origin = *cfg.MarketOrigin
	}
	if !validOrigin(origin) {
		return p, ErrHub
	}
	hub.Endpoint = cfg.Endpoint
	online, err := New(db, []Hub{hub}, func() bool { return cfg.Enabled }, transport)
	if err != nil {
		return p, err
	}
	online.now = p.catalog.now
	p.marketOrigin, _ = splitMarketURL(origin)
	p.catalog = online
	p.receipts = cfg.Receipts
	return p, nil
}

// RunCatalogSync keeps the local signed directory current without waiting
// for a browser. Only the configured Hub is contacted.
func (p *Previews) RunCatalogSync(ctx context.Context) {
	p.runCatalogSync(ctx, time.Minute)
}

func (p *Previews) runCatalogSync(ctx context.Context, interval time.Duration) {
	hub, err := p.resolveHub("")
	if err != nil || p.catalog.client == nil || p.catalog.hubs[hub].Endpoint == "" {
		return
	}
	failures := 0
	for ctx.Err() == nil && p.OnlineEnabled() {
		if err := p.refreshCatalog(ctx, hub, refreshNow); err != nil {
			failures = min(failures+1, 4)
		} else {
			failures = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(catalogDelay(interval, failures)):
		}
	}
}

// Stagger healthy polls by +/- 5 seconds per minute. Only background
// retries back off, leaving explicit imports and link recovery responsive.
func catalogDelay(interval time.Duration, failures int) time.Duration {
	base := min(interval<<failures, 15*interval)
	spread := base / 12
	low, high := base-spread, min(base+spread, 15*interval)
	return low + rand.N(high-low+1)
}

type refreshReason uint8

const (
	refreshBrowse refreshReason = iota
	refreshNow
)

// Browsing, periodic sync and indexed imports share one flight per Hub.
// A failed refresh must never extend a signed expiration.
type catalogRefresh struct {
	mu   sync.Mutex
	hubs map[string]*refreshState
}
type refreshState struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	until   time.Time
	err     error
}

func (p *Previews) syncIfDue(ctx context.Context, hub string) error {
	return p.refreshCatalog(ctx, hub, refreshBrowse)
}

// An explicit import preview can join an in-flight refresh, but cannot
// reuse a completed browsing window, even when its TTL has not elapsed.
func (p *Previews) refreshCatalog(ctx context.Context, hub string, reason refreshReason) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s := p.catalog
	if !s.allowed() {
		return ErrOffline
	}
	h, ok := s.hubs[hub]
	if !ok {
		return ErrHub
	}
	if h.Endpoint == "" || s.client == nil {
		return nil
	}
	gate := &p.refresh
	gate.mu.Lock()
	if gate.hubs == nil {
		gate.hubs = make(map[string]*refreshState)
	}
	state := gate.hubs[hub]
	if state != nil && state.cancel == nil && reason == refreshBrowse && s.now().Before(state.until) {
		gate.mu.Unlock()
		return state.err
	}
	if state == nil || state.cancel == nil {
		// Browsers and the background poller can leave independently.
		child, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		state = &refreshState{done: make(chan struct{}), cancel: cancel}
		gate.hubs[hub] = state
		go p.runRefresh(child, hub, state)
	}
	state.waiters++
	gate.mu.Unlock()

	select {
	case <-ctx.Done():
		gate.mu.Lock()
		state.waiters--
		if state.waiters == 0 && state.cancel != nil {
			delete(gate.hubs, hub)
			state.cancel()
		}
		gate.mu.Unlock()
		return ctx.Err()
	case <-state.done:
		return state.err
	}
}

func (p *Previews) runRefresh(ctx context.Context, hub string, state *refreshState) {
	s := p.catalog
	expires, err := s.refresh(ctx, hub)
	until := s.now()
	if err == nil {
		until = until.Add(5 * time.Minute)
		if expires.Before(until) {
			until = expires
		}
	}
	p.refresh.mu.Lock()
	state.cancel()
	state.cancel = nil
	state.err = err
	state.until = until
	close(state.done)
	p.refresh.mu.Unlock()
}

// A selected release can change between the cached listing and the Hub read.
// Let the next first-page request revalidate it without waiting for the TTL.
func (p *Previews) invalidateCatalog(hub string) {
	p.refresh.mu.Lock()
	defer p.refresh.mu.Unlock()
	if prior := p.refresh.hubs[hub]; prior != nil && prior.cancel == nil {
		delete(p.refresh.hubs, hub)
	}
}

func (p *Previews) resolveHub(alias string) (string, error) {
	if !p.OnlineEnabled() {
		return "", ErrOffline
	}
	if p.activeHub != "" {
		if alias != "" && alias != p.activeHub {
			return "", ErrHub
		}
		return p.activeHub, nil
	}
	if alias == "" && len(p.catalog.hubs) == 1 {
		for id := range p.catalog.hubs {
			return id, nil
		}
	}
	if _, ok := p.catalog.hubs[alias]; !ok {
		return "", ErrHub
	}
	return alias, nil
}
