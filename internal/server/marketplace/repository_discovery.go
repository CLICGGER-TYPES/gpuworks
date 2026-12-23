package marketplace

import (
	"context"
	"maps"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/outbound"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

// discoveryGate shares the first public connection between the requests that
// wait for it. A finished attempt is never reused: after a failure the next
// request tries again.
type discoveryGate struct {
	mu     sync.Mutex
	flight *discoveryFlight
}

type discoveryFlight struct {
	view    *sourceView
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	err     error
}

// Delay the first public connection until somebody actually opens the
// market. Startup, file imports and parsing a link never cause discovery.
func (r *Repository) onlinePreview(ctx context.Context, hub string) (*Previews, error) {
	v := r.current.Load()
	if !v.pending {
		return v.preview, nil
	}
	if hub != "" && hub != flitai {
		return nil, catalogError(ErrHub)
	}
	err := r.awaitDiscovery(ctx, v)
	current := r.current.Load()
	if current == v {
		return nil, catalogError(err)
	}
	if current.config.Mode != flitai || !current.config.Enabled {
		return nil, catalogError(ErrOffline)
	}
	return current.preview, nil
}

// awaitDiscovery joins or starts the attempt for one pending generation. A
// caller can leave at any time; the last one to leave cancels the attempt.
func (r *Repository) awaitDiscovery(ctx context.Context, v *sourceView) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	g := &r.discovery
	g.mu.Lock()
	f := g.flight
	if f == nil || f.view != v {
		child, cancel := context.WithCancel(context.Background())
		f = &discoveryFlight{view: v, done: make(chan struct{}), cancel: cancel}
		g.flight = f
		go r.runDiscovery(child, f)
	}
	f.waiters++
	g.mu.Unlock()
	select {
	case <-f.done:
		return f.err
	case <-v.changed:
		// An administrator selected another source meanwhile.
		return ErrOffline
	case <-ctx.Done():
		g.mu.Lock()
		f.waiters--
		if f.waiters == 0 {
			f.cancel()
			if g.flight == f {
				g.flight = nil
			}
		}
		g.mu.Unlock()
		return ctx.Err()
	}
}

func (r *Repository) runDiscovery(ctx context.Context, f *discoveryFlight) {
	defer f.cancel()
	go func() {
		select {
		case <-f.view.changed:
			f.cancel()
		case <-ctx.Done():
		}
	}()
	err := r.discoverPending(ctx, f.view)
	r.discovery.mu.Lock()
	f.err = err
	if r.discovery.flight == f {
		r.discovery.flight = nil
	}
	r.discovery.mu.Unlock()
	close(f.done)
}

// discoverPending contacts the market without holding the settings lock, so
// that a source an administrator selects in the meantime wins immediately.
func (r *Repository) discoverPending(ctx context.Context, v *sourceView) error {
	cfg, change, err := v.selected(dto.TemplateRepositoryUpdate{Mode: flitai, Enabled: true})
	if err != nil {
		return err
	}
	if err = r.discover(ctx, &cfg, &change, r.transport, flitai); err != nil {
		return err
	}
	next, err := r.build(cfg, nil)
	if err != nil {
		return err
	}
	r.update.Lock()
	defer r.update.Unlock()
	if r.current.Load() != v {
		return ErrOffline
	}
	return r.commit(ctx, v, next, cfg, change)
}

// Bind both directions: a new address may mirror a publisher only with the
// pinned keys, and a known address cannot silently switch to another ID.
func (c *repositoryConfig) privateOrigin() (string, error) {
	origin, _ := splitMarketURL(c.Endpoint)
	public, _ := splitMarketURL(c.PublicEndpoint)
	builtin, _ := splitMarketURL(flitaiEndpoint)
	if !validPrivateEndpoint(c.Endpoint) || origin == public || origin == builtin {
		return "", ErrHub
	}
	if id := c.PrivateOrigins[origin]; id != "" && c.Hub != "" && id != c.Hub {
		return "", ErrUntrusted
	}
	return origin, nil
}

// connectPrivate runs only on an explicit, version-checked administrator
// update. The first trust anchor is the selected origin's TLS certificate.
// Stage the complete signed directory before committing any keys or settings.
func (r *Repository) connectPrivate(ctx context.Context, c *repositoryConfig, change *marketstate.RepositoryChange) error {
	origin, err := c.privateOrigin()
	if err != nil {
		return err
	}
	bound := c.PrivateOrigins[origin]
	if bound == "" && c.Hub != "" {
		// Legacy administrators can still name an independently provisioned
		// publisher on mirrors without discovery. build checks its pin.
		return nil
	}
	if r.transport == nil {
		return ErrOffline
	}
	tr := r.transport.PrivateOnly()
	defer tr.CloseIdleConnections()
	if err = r.discover(ctx, c, change, tr, bound); err != nil {
		return err
	}
	if bound == "" {
		if len(c.PrivateOrigins) >= 64 {
			return ErrHub
		}
		c.PrivateOrigins = maps.Clone(c.PrivateOrigins)
		if c.PrivateOrigins == nil {
			c.PrivateOrigins = make(map[string]string)
		}
		c.PrivateOrigins[origin] = c.Hub
	}
	return nil
}

func (r *Repository) discover(ctx context.Context, c *repositoryConfig, change *marketstate.RepositoryChange, tr *outbound.SafeTransport, bound string) error {
	if tr == nil || !validOrigin(c.Endpoint) {
		return ErrHub
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	probe := &Service{client: catalogClient(tr), enabled: func() bool { return true }}
	target := Hub{Endpoint: marketAPIOrigin(c.Endpoint)}
	raw, err := probe.get(ctx, target, "catalog/trust.json")
	if err != nil {
		return err
	}
	var trust repositoryTrust
	if strictJSON(raw, &trust) != nil || !idPattern.MatchString(trust.Hub) || bound != "" && bound != trust.Hub {
		return ErrUntrusted
	}
	// Only FlitAI's own site can introduce the FlitAI identity. A mirror of it
	// has to present the keys that are already pinned.
	if c.Mode != flitai && trust.Hub == flitai && !c.pinned(flitai) {
		return ErrUntrusted
	}
	if err = c.pin(trust); err != nil {
		return err
	}
	h, err := trust.hub()
	if err != nil {
		return ErrUntrusted
	}
	s, err := New(r.db, []Hub{h}, nil, nil)
	if err != nil {
		return ErrUntrusted
	}
	if r.opts.Now != nil {
		s.now = r.opts.Now
	}
	change.HubID = h.ID
	_, _, err = s.stageCatalog(ctx, change, func(name string) ([]byte, error) {
		return probe.get(ctx, target, "catalog/"+name)
	})
	if err != nil {
		return err
	}
	c.Hub = h.ID
	return nil
}
