package marketplace

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/outbound"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

const (
	flitai         = "flitai"
	flitaiEndpoint = "https://flitai.io/marketplace"
	private        = "private"
	offline        = "offline"
)

type repositoryStore interface {
	PreviewStore
	TemplateRepository(context.Context) (string, error)
	SaveTemplateRepository(context.Context, marketstate.RepositoryChange) error
}

type repositoryTrust struct {
	Hub      string     `json:"hub_id"`
	Root     publicRoot `json:"root"`
	Official publicRoot `json:"official,omitzero"`
}

func (t repositoryTrust) hub() (Hub, error) {
	root, err := decode64(t.Root.Public)
	if err != nil {
		return Hub{}, ErrHub
	}
	h := Hub{ID: t.Hub, Roots: distribution.Keys{t.Root.ID: root}, Official: distribution.Keys{}}
	if t.Official != (publicRoot{}) {
		official, err := decode64(t.Official.Public)
		if err != nil {
			return Hub{}, ErrHub
		}
		h.Official[t.Official.ID] = official
	}
	return h, nil
}

type repositoryConfig struct {
	Mode           string            `json:"mode"`
	Hub            string            `json:"hub_id"`
	Enabled        bool              `json:"enabled"`
	Endpoint       string            `json:"endpoint,omitempty"`
	MarketOrigin   string            `json:"market_origin,omitempty"`
	Receipts       bool              `json:"import_receipts,omitempty"`
	PublicEndpoint string            `json:"flitai_endpoint,omitempty"`
	PublicOrigin   string            `json:"flitai_origin,omitempty"`
	Roots          []repositoryTrust `json:"roots,omitempty"`
	PrivateOrigins map[string]string `json:"private_origins,omitempty"` // canonical host:port -> pinned hub ID
	OfflineHub     string            `json:"offline_hub,omitempty"`
	BundleSHA      string            `json:"bundle_sha,omitempty"`
	Count          int               `json:"count,omitempty"`
	Expires        string            `json:"expires,omitempty"`
	Version        uint64            `json:"version"`
}

// A new root is an explicit administrator action. A mirror of an existing
// publisher must retain its identity, including its independent official key.
func (c *repositoryConfig) pin(t repositoryTrust) error {
	for _, old := range c.Roots {
		if old.Hub == t.Hub {
			if old != t {
				return ErrUntrusted
			}
			return nil
		}
	}
	if len(c.Roots) >= 64 {
		return ErrHub
	}
	c.Roots = append(c.Roots, t)
	return nil
}

type sourceView struct {
	config      repositoryConfig
	raw         string
	preview     *Previews
	changed     chan struct{}
	unavailable bool
	pending     bool // a new FlitAI installation, before the first market read
}

// Repository publishes immutable configurations. Each request uses one
// generation, including its own preview tickets, caches and sync flights.
type Repository struct {
	db          repositoryStore
	opts        OfflineConfig
	inventory   Inventory
	transport   *outbound.SafeTransport
	privateOnly bool
	current     atomic.Pointer[sourceView]
	update      sync.Mutex
	sends       sync.RWMutex
}

// OpenRepository never falls back to a network source on a storage error.
// Existing installations keep their operator-provisioned offline materials.
func OpenRepository(ctx context.Context, db repositoryStore, inventory Inventory, opts OfflineConfig, transport *outbound.SafeTransport) (*Repository, error) {
	r := &Repository{db: db, inventory: inventory, opts: opts, transport: transport}
	raw, err := db.TemplateRepository(ctx)
	if err != nil {
		return nil, err
	}
	// This deployment-level lock cannot be removed by a settings write.
	_, policyErr := os.Lstat(filepath.Join(opts.Directory, "private-only"))
	if policyErr != nil && !errors.Is(policyErr, fs.ErrNotExist) {
		return nil, policyErr
	}
	r.privateOnly = policyErr == nil
	cfg := repositoryConfig{Mode: flitai, Hub: flitai}
	if raw != "" {
		if strictJSON([]byte(raw), &cfg) != nil || cfg.Version == 0 {
			return nil, ErrHub
		}
		// Keep accepting administrator-provisioned key rotations and
		// withdrawals after the source has been changed in the console.
		if err = r.bootstrapTrust(ctx, &cfg); err != nil {
			return nil, err
		}
	} else if err = r.bootstrap(ctx, &cfg); err != nil {
		return nil, err
	}
	if r.privateOnly && cfg.Mode == flitai {
		cfg.Mode, cfg.Hub, cfg.Endpoint, cfg.MarketOrigin = offline, cfg.OfflineHub, "", ""
		cfg.Enabled, cfg.Receipts = false, false
	}
	if opts.ReadOnly {
		cfg.Enabled = false
	}
	var b offlineBundle
	if cfg.Mode == offline && cfg.BundleSHA != "" && cfg.Hub == cfg.OfflineHub && !opts.ReadOnly {
		b, err = r.loadBundle(ctx, cfg.BundleSHA)
		// Keep file imports and the administrator's recovery path available.
		if err != nil {
			cfg.BundleSHA = ""
			cfg.OfflineHub = ""
			cfg.Count = 0
			cfg.Expires = ""
		}
	}
	v, buildErr := r.build(cfg, b)
	if buildErr != nil {
		return nil, buildErr
	}
	v.raw = raw
	v.unavailable = err != nil
	r.current.Store(v)
	return r, err
}

func (r *Repository) bootstrapTrust(ctx context.Context, c *repositoryConfig) error {
	// A distribution may ship a pinned public preset instead of discovering
	// keys on the first market read.
	path := func(name string) ([]byte, error) { return readMaterial(filepath.Join(r.opts.Directory, name)) }
	preset, err := path("flitai.json")
	if err == nil {
		var d struct {
			repositoryTrust
			Endpoint string `json:"endpoint"`
			Origin   string `json:"market_origin"`
		}
		if strictJSON(preset, &d) != nil || d.Hub != flitai || d.Official == (publicRoot{}) || !validOrigin(d.Endpoint) || d.Origin != "" && !validOrigin(d.Origin) {
			return ErrHub
		}
		if err = c.pin(d.repositoryTrust); err != nil {
			return err
		}
		if c.PublicEndpoint == "" {
			c.PublicEndpoint, c.PublicOrigin = d.Endpoint, d.Origin
			if c.Mode == flitai {
				c.Endpoint, c.MarketOrigin = d.Endpoint, d.Origin
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	raw, err := path("trust.json")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	var t repositoryTrust
	if err != nil || strictJSON(raw, &t) != nil {
		return ErrHub
	}
	if err = c.pin(t); err != nil {
		return err
	}
	if _, err = OpenOffline(ctx, r.db, r.inventory, r.opts); err != nil {
		return err
	}
	if c.Version > 0 {
		// Older settings stored an empty alias with a separate operator pin.
		if c.Mode == private && c.Hub == "" {
			c.Hub = t.Hub
		}
		return nil
	}
	c.Hub = t.Hub
	if t.Hub != flitai {
		c.Mode = offline
		c.Endpoint = ""
		c.MarketOrigin = ""
	}
	return nil
}

func (r *Repository) bootstrap(ctx context.Context, c *repositoryConfig) error {
	if err := r.bootstrapTrust(ctx, c); err != nil {
		return err
	}
	if r.opts.ReadOnly || r.privateOnly && c.Hub == flitai {
		return nil
	}
	raw, err := readMaterial(filepath.Join(r.opts.Directory, "online.json"))
	if errors.Is(err, fs.ErrNotExist) {
		// Never treat a previously provisioned offline trust directory as
		// consent to contact the public market.
		if c.Mode == flitai && len(c.Roots) == 0 {
			c.PublicEndpoint, c.Endpoint = flitaiEndpoint, flitaiEndpoint
		}
		c.Enabled = c.Mode == flitai && c.Endpoint != "" && r.transport != nil
		return nil
	}
	if err != nil {
		return err
	}
	var legacy struct {
		Enabled  bool   `json:"enabled"`
		Receipts bool   `json:"import_receipts"`
		Hub      string `json:"hub_id"`
		Endpoint string `json:"endpoint"`
		Origin   string `json:"market_origin"`
	}
	// Invalid legacy opt-ins leave local imports and the settings UI usable.
	if len(c.Roots) != 0 && strictJSON(raw, &legacy) == nil && legacy.Enabled && legacy.Hub == c.Hub &&
		validOrigin(legacy.Endpoint) && (legacy.Origin == "" || validOrigin(legacy.Origin)) {
		c.Enabled, c.Endpoint, c.MarketOrigin = true, legacy.Endpoint, legacy.Origin
		if c.Hub == flitai && (c.PublicEndpoint == "" || c.PublicEndpoint == legacy.Endpoint) {
			c.PublicEndpoint, c.PublicOrigin, c.Receipts = legacy.Endpoint, legacy.Origin, legacy.Receipts
		} else {
			c.Mode = private
		}
	}
	return nil
}

func validOrigin(raw string) bool {
	host, path := splitMarketURL(raw)
	return len(raw) <= 512 && host != "" && validMarketPath(path)
}

func validMarketPath(path string) bool {
	return path == "" || path == "/" || path == "/marketplace" || path == "/marketplace/"
}

// /marketplace is the web page. The Hub API and /import links are served
// from the same origin, never relative to the web page.
func marketAPIOrigin(endpoint string) string {
	_, path := splitMarketURL(endpoint)
	return strings.TrimSuffix(endpoint, path)
}

func validPrivateEndpoint(raw string) bool {
	if !validOrigin(raw) {
		return false
	}
	u, _ := url.Parse(raw)
	ip, err := netip.ParseAddr(u.Hostname())
	return err != nil || ip.Unmap().IsPrivate() || ip.Unmap().IsLoopback()
}

func (r *Repository) build(c repositoryConfig, b offlineBundle) (*sourceView, error) {
	// Legacy addresses without a publisher require an explicit save to
	// initiate discovery. Never guess the publisher from unrelated roots.
	if c.Mode == private && c.Hub == "" {
		c.Enabled = false
	}
	v := &sourceView{config: c, changed: make(chan struct{})}
	var hubs []Hub
	known := false
	for _, t := range c.Roots {
		h, err := t.hub()
		if err != nil {
			return nil, err
		}
		if t.Hub == c.Hub {
			known = true
			if c.Enabled {
				h.Endpoint = c.Endpoint
			}
		}
		hubs = append(hubs, h)
	}
	tr := r.transport
	switch c.Mode {
	case flitai:
		if r.privateOnly {
			return nil, ErrOffline
		}
		if c.Hub != flitai || c.Endpoint != c.PublicEndpoint {
			return nil, ErrHub
		}
	case private:
		if _, err := c.privateOrigin(); err != nil {
			return nil, err
		}
		if tr != nil {
			tr = tr.PrivateOnly()
		}
	case offline:
		if c.Enabled || c.Endpoint != "" || c.MarketOrigin != "" {
			return nil, ErrHub
		}
	default:
		return nil, ErrHub
	}
	v.pending = c.Mode == flitai && c.Enabled && !known
	if (c.Enabled || b != nil || c.Mode == offline && c.Hub != "") && !known && !v.pending {
		return nil, ErrUntrusted
	}
	if c.Enabled && (tr == nil || !validOrigin(c.Endpoint)) {
		return nil, ErrHub
	}
	if !c.Enabled {
		tr = nil
	}
	if c.MarketOrigin != "" && !validOrigin(c.MarketOrigin) {
		return nil, ErrHub
	}
	var svc *Service
	var err error
	enabled := func() bool { return (c.Enabled || b != nil) && r.current.Load() == v }
	if len(hubs) == 0 {
		svc = &Service{db: r.db, now: time.Now, enabled: enabled}
	} else {
		svc, err = New(r.db, hubs, enabled, tr)
		if err != nil {
			return nil, err
		}
	}
	if r.opts.Now != nil {
		svc.now = r.opts.Now
	}
	if svc.client != nil {
		svc.client.Transport = sourceTransport{repository: r, view: v, next: svc.client.Transport}
	}
	svc.bundle = b
	p := NewPreviews(svc, r.db, r.inventory)
	p.imports, p.activeHub = r.opts.Imports, c.Hub
	p.receipts = c.Mode == flitai && c.Receipts
	origin := c.MarketOrigin
	if origin == "" {
		origin = c.Endpoint
	}
	if c.Enabled {
		p.marketOrigin, _ = splitMarketURL(origin)
	}
	v.preview = p
	return v, nil
}

func (r *Repository) Settings() dto.TemplateRepository {
	v := r.current.Load()
	c := v.config
	ids := make([]string, 0, len(c.Roots))
	for _, t := range c.Roots {
		ids = append(ids, t.Hub)
	}
	slices.Sort(ids)
	data, _ := json.Marshal(c)
	return dto.TemplateRepository{
		Mode: c.Mode, Revision: digest(data), HubID: c.Hub, Endpoint: c.Endpoint, MarketOrigin: c.MarketOrigin, Enabled: c.Enabled,
		FlitAIEndpoint: c.PublicEndpoint, FlitAIOrigin: c.PublicOrigin, PrivateOnly: r.privateOnly, TrustedHubs: ids, OfflineHub: c.OfflineHub, OfflineCount: c.Count, OfflineExpiresAt: c.Expires, OfflineUnavailable: v.unavailable, ReadOnly: r.opts.ReadOnly,
	}
}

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
	return r.applyLocked(ctx, in, data)
}

func (r *Repository) applyLocked(ctx context.Context, in dto.TemplateRepositoryUpdate, data []byte) (dto.TemplateRepository, error) {
	old := r.current.Load()
	cfg := old.config
	cfg.Roots = slices.Clone(cfg.Roots)
	var empty dto.TemplateRepository
	if r.opts.ReadOnly || r.privateOnly && in.Mode == flitai {
		return empty, ErrOffline
	}
	if in.Revision != r.Settings().Revision {
		return empty, marketstate.ErrConflict
	}
	if err := cfg.selectSource(in); err != nil {
		return empty, err
	}
	change := marketstate.RepositoryChange{Previous: old.raw, HubID: cfg.Hub}
	if cfg.Mode == private && cfg.Enabled && data == nil {
		if err := r.connectPrivate(ctx, &cfg, &change); err != nil {
			return empty, err
		}
	} else if cfg.Mode == flitai && cfg.Enabled && data == nil &&
		!slices.ContainsFunc(cfg.Roots, func(t repositoryTrust) bool { return t.Hub == flitai }) {
		if err := r.discover(ctx, &cfg, &change, r.transport, flitai); err != nil {
			return empty, err
		}
	}
	var b offlineBundle
	var err error
	if data != nil {
		if cfg.Mode != offline {
			return empty, ErrHub
		}
		b, err = readBundle(ctx, data)
		if err == nil && cfg.Hub == "" {
			// Only select a previously pinned authority that verifies the
			// signed key list. The archive cannot add its own trust root.
			for _, t := range cfg.Roots {
				h, keyErr := t.hub()
				if keyErr != nil {
					return empty, keyErr
				}
				if _, keyErr = h.decodeKeys(b["keys.json"]); keyErr == nil {
					cfg.Hub, change.HubID = h.ID, h.ID
					break
				}
			}
			if cfg.Hub == "" {
				return empty, ErrUntrusted
			}
		}
	} else if cfg.Mode == offline && cfg.BundleSHA != "" && cfg.Hub == cfg.OfflineHub {
		b, err = r.loadBundle(ctx, cfg.BundleSHA)
	}
	if err != nil {
		return empty, err
	}
	next, err := r.build(cfg, b)
	if err != nil {
		return empty, err
	}
	if b != nil {
		cfg.Count, err = b.validate(ctx, next.preview.catalog, &change)
		if err != nil {
			return empty, err
		}
		expires := change.Material[0].ExpiresAt
		for _, row := range change.Material[1:] {
			if row.ExpiresAt.Before(expires) {
				expires = row.ExpiresAt
			}
		}
		cfg.Expires = expires.UTC().Format(time.RFC3339)
		if data != nil {
			cfg.OfflineHub, cfg.BundleSHA = cfg.Hub, digest(data)
			if err = r.publishBundle(cfg.BundleSHA, data); err != nil {
				return empty, err
			}
		}
		next.config = cfg
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		return empty, err
	}
	change.Next = string(encoded)
	next.raw = change.Next
	// An old sync flight cannot initiate another request after this point.
	r.sends.Lock()
	err = r.db.SaveTemplateRepository(ctx, change)
	if err == nil {
		r.current.Store(next)
		close(old.changed)
	}
	r.sends.Unlock()
	if err != nil {
		if data != nil && cfg.BundleSHA != old.config.BundleSHA {
			_ = os.Remove(r.bundlePath(cfg.BundleSHA))
		}
		return empty, err
	}
	if validDigest(old.config.BundleSHA) && old.config.BundleSHA != cfg.BundleSHA {
		_ = os.Remove(r.bundlePath(old.config.BundleSHA))
	}
	return r.Settings(), nil
}
