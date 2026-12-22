package marketplace

import (
	"context"
	"maps"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/outbound"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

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
	r.update.Lock()
	defer r.update.Unlock()
	if current := r.current.Load(); current != v {
		if current.config.Mode != flitai || !current.config.Enabled {
			return nil, catalogError(ErrOffline)
		}
		return current.preview, nil
	}
	_, err := r.applyLocked(ctx, dto.TemplateRepositoryUpdate{Revision: r.Settings().Revision, Mode: flitai, Enabled: true}, nil)
	if err != nil {
		return nil, catalogError(err)
	}
	return r.current.Load().preview, nil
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
