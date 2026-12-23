package marketplace

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"net/http"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/outbound"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

// Hub holds the pinned keys for one publisher. Roots signs only the platform
// key list. An empty Official key set cannot verify any official releases.
type Hub struct {
	ID, Endpoint    string
	Roots, Official distribution.Keys
}

// CatalogStore atomically compares all three streams before accepting
// a verified update or binding a release to its manifest.
type CatalogStore interface {
	CommunityStreams(context.Context, string) ([]marketstate.Stream, error)
	CommunityReleaseBinding(ctx context.Context, hub, plan, release string) (string, error)
	RecheckCommunityStreams(context.Context, string, []marketstate.Stream, time.Time) error
	AcceptCommunityMaterial(context.Context, string, []marketstate.Stream, *marketstate.Stream, []marketstate.Binding) error
	CommunityInstalled(context.Context, string) ([]marketstate.InstalledVersion, error)
}

type Service struct {
	bundle  offlineBundle
	db      CatalogStore
	hubs    map[string]Hub
	enabled func() bool
	client  *http.Client
	now     func() time.Time
	checks  sync.Map // configured hub ID -> catalogCheck, no signed bytes
	reads   releaseReads
	indexes indexCache
}

// catalogClient bounds a whole exchange, which suits the metadata documents.
// download reads an artifact under the deadline of its ticket instead.
func catalogClient(transport *outbound.SafeTransport) *http.Client {
	return &http.Client{Transport: transport, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// New copies the provisioned trust roots. An offline installation needs no
// HTTP transport or endpoint. Only an explicit policy can allow networking.
func New(db CatalogStore, presets []Hub, enabled func() bool, transport *outbound.SafeTransport) (*Service, error) {
	if db == nil || len(presets) == 0 {
		return nil, ErrHub
	}
	s := &Service{db: db, hubs: map[string]Hub{}, enabled: enabled, now: func() time.Time { return time.Now().UTC() }}
	if transport != nil {
		s.client = catalogClient(transport)
	}
	for _, h := range presets {
		if !idPattern.MatchString(h.ID) || s.hubs[h.ID].ID != "" || len(h.Roots) == 0 || h.Official == nil {
			return nil, ErrHub
		}
		if h.Endpoint != "" {
			if !validOrigin(h.Endpoint) {
				return nil, ErrHub
			}
			h.Endpoint = marketAPIOrigin(h.Endpoint)
		}
		known := distribution.TrustedKeys()
		for _, group := range []*distribution.Keys{&h.Roots, &h.Official} {
			cloned := distribution.Keys{}
			for id, pub := range *group {
				if !validNewKey(known, id, pub) {
					return nil, ErrHub
				}
				cloned[id] = bytes.Clone(pub)
				known[id] = pub
			}
			*group = cloned
		}
		s.hubs[h.ID] = h
	}
	return s, nil
}

func validNewKey(keys distribution.Keys, id string, pub ed25519.PublicKey) bool {
	if !idPattern.MatchString(id) || len(pub) != ed25519.PublicKeySize || keys[id] != nil {
		return false
	}
	for _, key := range keys {
		if bytes.Equal(pub, key) {
			return false
		}
	}
	return true
}

type head struct {
	HubID     string    `json:"hub_id"`
	Revision  int64     `json:"revision"`
	ExpiresAt time.Time `json:"expires_at"`
}

type onlineKey struct {
	ID        string    `json:"key_id"`
	Purpose   string    `json:"purpose"`
	Public    string    `json:"public_key"`
	NotBefore time.Time `json:"not_before"`
	ExpiresAt time.Time `json:"expires_at"`
	Status    string    `json:"status"`
}

type keyList struct {
	head
	Keys []onlineKey `json:"keys"`
}

func (list keyList) active(purpose string, now time.Time) distribution.Keys {
	keys := distribution.Keys{}
	if !list.ExpiresAt.After(now) {
		return keys
	}
	for _, k := range list.Keys {
		if k.Purpose == purpose && k.Status == "active" && !now.Before(k.NotBefore) && now.Before(k.ExpiresAt) {
			keys[k.ID], _ = decode64(k.Public)
		}
	}
	return keys
}

func (h Hub) decodeKeys(raw []byte) (keyList, error) {
	var list keyList
	_, payload, err := open(raw, keysPurpose, h.Roots)
	if err != nil {
		return list, err
	}
	if strictJSON(payload, &list) != nil || list.HubID != h.ID || list.Keys == nil || len(list.Keys) > 256 {
		return list, ErrInvalid
	}
	known := distribution.TrustedKeys()
	for _, roots := range []distribution.Keys{h.Roots, h.Official} {
		for id, pub := range roots {
			known[id] = pub
		}
	}
	for _, k := range list.Keys {
		pub, err := decode64(k.Public)
		if err != nil || !validNewKey(known, k.ID, pub) || k.NotBefore.IsZero() || !k.ExpiresAt.After(k.NotBefore) ||
			(k.Status != "active" && k.Status != "revoked") {
			return list, ErrUntrusted
		}
		switch k.Purpose {
		case indexPurpose, revocationPurpose, releasePurpose, detailPurpose:
		default:
			return list, ErrUntrusted
		}
		known[k.ID] = pub
	}
	return list, nil
}

// Revocations are durable tombstones. They must remain in subsequent full
// snapshots, even after their old verification interval has ended.
func (list keyList) extends(old keyList) bool {
	byID := map[string]onlineKey{}
	for _, k := range list.Keys {
		byID[k.ID] = k
	}
	for _, k := range old.Keys {
		next, ok := byID[k.ID]
		if k.Status == "revoked" && (!ok || next.Status != "revoked") {
			return false
		}
		if ok && (next.Purpose != k.Purpose || next.Public != k.Public) {
			return false
		}
	}
	return true
}

type Revocation struct {
	PlanID    string    `json:"plan_id"`
	ReleaseID string    `json:"release_id"`
	Reason    string    `json:"reason"`
	RevokedAt time.Time `json:"revoked_at"`
}

type revocationList struct {
	head
	Items []Revocation `json:"revocations"`
}

func (r revocationList) entries() (map[string]Revocation, error) {
	out := make(map[string]Revocation)
	if r.Items == nil {
		return nil, ErrInvalid
	}
	for _, item := range r.Items {
		if !idPattern.MatchString(item.PlanID) || !idPattern.MatchString(item.ReleaseID) ||
			strings.TrimSpace(item.Reason) == "" || item.RevokedAt.IsZero() || out[item.ReleaseID].ReleaseID != "" {
			return nil, ErrInvalid
		}
		out[item.ReleaseID] = item
	}
	return out, nil
}

type snapshot struct {
	hub              Hub
	rows             []marketstate.Stream
	keys             keyList
	revoked          map[string]Revocation
	revocationSigner string
	indexes          *indexCache
}

func (x snapshot) row(stream string) marketstate.Stream {
	for _, r := range x.rows {
		if r.Stream == stream {
			return r
		}
	}
	return marketstate.Stream{}
}

// Successful checks between database checkpoints are scoped to the exact
// signed snapshot. Never carry a timestamp across a key or document change.
type catalogCheck struct {
	digests [3]string
	at      time.Time
}

func (x snapshot) digests() [3]string {
	return [3]string{x.row("keys").Digest, x.row("revocations").Digest, x.row("index").Digest}
}

// Read previously verified revocations even if their signer has since been
// retired. Stale data can block use but can never authorize online work.
func (s *Service) snapshot(ctx context.Context, id string) (snapshot, error) {
	h, ok := s.hubs[id]
	if !ok {
		return snapshot{}, ErrHub
	}
	rows, err := s.db.CommunityStreams(ctx, id)
	if err != nil {
		return snapshot{}, err
	}
	x := snapshot{hub: h, rows: rows, indexes: &s.indexes}
	for _, r := range rows {
		if r.HubID != id || r.Revision < 1 || r.Digest != digest(r.SignedBytes) {
			return snapshot{}, ErrMismatch
		}
		switch r.Stream {
		case "keys":
			x.keys, err = h.decodeKeys(r.SignedBytes)
			if err != nil {
				return snapshot{}, err
			}
			if !x.matches(r, x.keys.head) {
				return snapshot{}, ErrMismatch
			}
		case "revocations":
			var env envelope
			if strictJSON(r.SignedBytes, &env) != nil {
				return snapshot{}, ErrInvalid
			}
			raw, err := decode64(env.Payload)
			var list revocationList
			if err != nil || strictJSON(raw, &list) != nil || !x.matches(r, list.head) {
				return snapshot{}, ErrMismatch
			}
			x.revocationSigner = env.KeyID
			x.revoked, err = list.entries()
			if err != nil {
				return snapshot{}, err
			}
		}
	}
	if v, ok := s.checks.Load(id); ok {
		check := v.(catalogCheck)
		if check.digests == x.digests() {
			for i := range x.rows {
				if check.at.After(x.rows[i].VerifiedAt) {
					x.rows[i].VerifiedAt = check.at
				}
			}
		}
	}
	return x, nil
}

func (x snapshot) matches(r marketstate.Stream, h head) bool {
	return h.HubID == x.hub.ID && h.Revision == r.Revision && h.ExpiresAt.Equal(r.ExpiresAt)
}

func (x snapshot) trusted(now time.Time) error {
	if x.keys.Revision == 0 {
		return ErrUntrusted
	}
	if !now.Before(x.keys.ExpiresAt) {
		return ErrExpired
	}
	return nil
}

type Verification struct {
	KeysRevision, RevocationsRevision, IndexRevision int64
	LastVerifiedAt                                   time.Time
	Stale                                            bool
}

func (x snapshot) status(now time.Time) Verification {
	r := x.row("revocations")
	// A newly imported key list may retire the signer of a still-unexpired
	// withdrawal list. Keep its denials, but don't report it as current.
	_, active := x.keys.active(revocationPurpose, now)[x.revocationSigner]
	return Verification{KeysRevision: x.keys.Revision, RevocationsRevision: r.Revision, IndexRevision: x.row("index").Revision,
		LastVerifiedAt: r.VerifiedAt, Stale: !active || !now.Before(r.ExpiresAt)}
}
