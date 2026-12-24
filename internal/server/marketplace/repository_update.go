package marketplace

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

func (c *repositoryConfig) selectSource(in dto.TemplateRepositoryUpdate) error {
	c.Mode, c.Hub, c.Enabled = in.Mode, strings.TrimSpace(in.HubID), in.Enabled
	c.Endpoint, c.MarketOrigin = strings.TrimSpace(in.Endpoint), strings.TrimSpace(in.MarketOrigin)
	if c.Mode == flitai {
		c.Hub = flitai
		if c.PublicEndpoint == "" {
			c.PublicEndpoint = flitaiEndpoint
		}
		if c.Endpoint != "" && c.Endpoint != c.PublicEndpoint || c.MarketOrigin != "" && c.MarketOrigin != c.PublicOrigin || in.Trust != "" {
			return ErrHub
		}
		c.Endpoint, c.MarketOrigin = c.PublicEndpoint, c.PublicOrigin
	}
	if in.Trust != "" {
		var t repositoryTrust
		if len(in.Trust) > 8192 || strictJSON([]byte(in.Trust), &t) != nil || c.Hub != "" && t.Hub != c.Hub {
			return ErrUntrusted
		}
		if err := c.pin(t); err != nil {
			return err
		}
		c.Hub = t.Hub
	}
	if c.Hub != "" && !idPattern.MatchString(c.Hub) {
		return ErrHub
	}
	if c.Mode != flitai {
		c.Receipts = false
	}
	c.Version++
	return nil
}

func (r *Repository) SetRepository(ctx context.Context, in dto.TemplateRepositoryUpdate, data []byte) (dto.TemplateRepository, error) {
	result, err := r.apply(ctx, in, data)
	if errors.Is(err, ErrHub) {
		return result, messages.NewProductError(messages.ErrorCommunityRequest, "invalid repository configuration", nil)
	}
	if err != nil {
		return result, catalogError(err)
	}
	return result, nil
}

func (r *Repository) apply(ctx context.Context, in dto.TemplateRepositoryUpdate, data []byte) (dto.TemplateRepository, error) {
	r.update.Lock()
	defer r.update.Unlock()
	old := r.current.Load()
	var empty dto.TemplateRepository
	if r.opts.ReadOnly || r.privateOnly && in.Mode == flitai {
		return empty, ErrOffline
	}
	if in.Revision != r.Settings().Revision {
		return empty, marketstate.ErrConflict
	}
	cfg, change, err := old.selected(in)
	if err != nil {
		return empty, err
	}
	if cfg.Mode == private && cfg.Enabled && data == nil {
		err = r.connectPrivate(ctx, &cfg, &change)
	} else if cfg.Mode == flitai && cfg.Enabled && data == nil && !cfg.pinned(flitai) {
		err = r.discover(ctx, &cfg, &change, r.transport, flitai)
	}
	if err != nil {
		return empty, err
	}
	var b offlineBundle
	if data != nil {
		if cfg.Mode != offline {
			return empty, ErrHub
		}
		if b, err = readBundle(ctx, data); err != nil {
			return empty, err
		}
		if cfg.Hub == "" {
			if cfg.Hub, err = cfg.bundlePublisher(b); err != nil {
				return empty, err
			}
			change.HubID = cfg.Hub
		}
	}
	next, err := r.stage(ctx, &cfg, &change, b)
	if err != nil {
		return empty, err
	}
	if data != nil {
		cfg.OfflineHub, cfg.BundleSHA = cfg.Hub, digest(data)
		if err = r.publishBundle(cfg.BundleSHA, data); err != nil {
			return empty, err
		}
	}
	if err = r.commit(ctx, old, next, cfg, change); err != nil {
		if data != nil && cfg.BundleSHA != old.config.BundleSHA {
			_ = os.Remove(r.bundlePath(cfg.BundleSHA))
		}
		return empty, err
	}
	return r.Settings(), nil
}

// selected starts an update from this generation without changing it.
func (v *sourceView) selected(in dto.TemplateRepositoryUpdate) (repositoryConfig, marketstate.RepositoryChange, error) {
	cfg := v.config
	cfg.Roots = slices.Clone(cfg.Roots)
	err := cfg.selectSource(in)
	return cfg, marketstate.RepositoryChange{Previous: v.raw, HubID: cfg.Hub}, err
}

func (c *repositoryConfig) pinned(hub string) bool {
	return slices.ContainsFunc(c.Roots, func(t repositoryTrust) bool { return t.Hub == hub })
}

// Only select a previously pinned authority that verifies the signed key
// list. The archive cannot add its own trust root.
func (c *repositoryConfig) bundlePublisher(b offlineBundle) (string, error) {
	for _, t := range c.Roots {
		h, err := t.hub()
		if err != nil {
			return "", err
		}
		if _, err = h.decodeKeys(b["keys.json"]); err == nil {
			return h.ID, nil
		}
	}
	return "", ErrUntrusted
}

// stage builds the next generation with an uploaded archive or, in offline
// mode, the one installed earlier. An installed archive that has become
// unusable must not keep the server online: the selection then takes effect
// without a catalog, and only an upload is refused for its contents.
func (r *Repository) stage(ctx context.Context, cfg *repositoryConfig, change *marketstate.RepositoryChange, uploaded offlineBundle) (*sourceView, error) {
	b := uploaded
	reuse := b == nil && cfg.Mode == offline && cfg.BundleSHA != "" && cfg.Hub == cfg.OfflineHub
	seen := *change
	var err error
	if reuse {
		b, err = r.loadBundle(ctx, cfg.BundleSHA)
	}
	var next *sourceView
	if err == nil {
		if next, err = r.build(*cfg, b); err == nil && b != nil {
			err = cfg.validateBundle(ctx, b, next.preview.catalog, change)
		}
	}
	if reuse && unusableBundle(err) {
		*change = seen
		cfg.dropBundle()
		if next, err = r.build(*cfg, nil); err == nil {
			next.unavailable = true
		}
	}
	return next, err
}

func unusableBundle(err error) bool {
	return slices.ContainsFunc([]error{ErrExpired, ErrRollback, ErrRevoked, ErrMismatch, ErrArtifact, ErrInvalid, ErrUntrusted},
		func(known error) bool { return errors.Is(err, known) })
}

func (c *repositoryConfig) dropBundle() {
	c.BundleSHA, c.OfflineHub, c.Count, c.Expires = "", "", 0, ""
}

func (c *repositoryConfig) validateBundle(ctx context.Context, b offlineBundle, s *Service, change *marketstate.RepositoryChange) error {
	count, err := b.validate(ctx, s, change)
	if err != nil {
		return err
	}
	expires := change.Material[0].ExpiresAt
	for _, row := range change.Material[1:] {
		if row.ExpiresAt.Before(expires) {
			expires = row.ExpiresAt
		}
	}
	c.Count, c.Expires = count, expires.UTC().Format(time.RFC3339)
	return nil
}

// commit saves the configuration and its signed documents in one transaction
// and then switches to the new generation. The caller holds r.update.
func (r *Repository) commit(ctx context.Context, old, next *sourceView, cfg repositoryConfig, change marketstate.RepositoryChange) error {
	encoded, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	change.Next = string(encoded)
	next.config, next.raw = cfg, change.Next
	// An old sync flight cannot initiate another request after this point.
	r.sends.Lock()
	err = r.db.SaveTemplateRepository(ctx, change)
	if err == nil {
		r.current.Store(next)
		close(old.changed)
	}
	r.sends.Unlock()
	if err == nil && validDigest(old.config.BundleSHA) && old.config.BundleSHA != cfg.BundleSHA {
		_ = os.Remove(r.bundlePath(old.config.BundleSHA))
	}
	return err
}
