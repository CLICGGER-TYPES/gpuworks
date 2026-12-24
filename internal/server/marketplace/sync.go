package marketplace

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

const maxDocument = 16 << 20

func (s *Service) allowed() bool { return s.enabled != nil && s.enabled() }

// ImportKeys and ImportRevocations are also available to offline callers.
// They use exactly the same rollback checks as an online refresh.
func (s *Service) ImportKeys(ctx context.Context, hub string, raw []byte) error {
	return s.accept(ctx, hub, "keys", raw)
}
func (s *Service) ImportRevocations(ctx context.Context, hub string, raw []byte) error {
	return s.accept(ctx, hub, "revocations", raw)
}

func (s *Service) accept(ctx context.Context, hub, stream string, raw []byte) error {
	if len(raw) == 0 || len(raw) > maxDocument {
		return ErrInvalid
	}
	x, err := s.snapshot(ctx, hub)
	if err != nil {
		return err
	}
	return s.acceptStream(ctx, x, stream, raw)
}

func (s *Service) acceptStream(ctx context.Context, x snapshot, stream string, raw []byte) error {
	hub := x.hub.ID
	now := s.now()
	if stream != "keys" {
		if err := x.trusted(now); err != nil {
			return err
		}
	}
	var h head
	var pins []marketstate.Binding
	switch stream {
	case "keys":
		list, err := x.hub.decodeKeys(raw)
		if err != nil {
			return err
		}
		if !list.extends(x.keys) {
			return ErrRollback
		}
		h = list.head
	case "revocations":
		_, payload, err := open(raw, revocationPurpose, x.keys.active(revocationPurpose, now))
		if err != nil {
			return err
		}
		var list revocationList
		if strictJSON(payload, &list) != nil {
			return ErrInvalid
		}
		entries, err := list.entries()
		if err != nil {
			return err
		}
		for id, old := range x.revoked {
			if entries[id] != old {
				return ErrRollback
			}
		}
		h = list.head
	case "index":
		idx, err := x.decodeIndex(raw, now)
		if err != nil {
			return err
		}
		h = idx.head
		for _, p := range idx.Plans {
			pins = append(pins, marketstate.Binding{HubID: hub, ReleaseID: p.ReleaseID, ManifestSHA: p.ManifestSHA})
		}
	default:
		return ErrInvalid
	}
	if h.HubID != hub || h.Revision < 1 || h.ExpiresAt.IsZero() {
		return ErrInvalid
	}
	if !now.Before(h.ExpiresAt) {
		return ErrExpired
	}
	next := marketstate.Stream{HubID: hub, Stream: stream, Revision: h.Revision, SignedBytes: raw, Digest: digest(raw), VerifiedAt: now, ExpiresAt: h.ExpiresAt}
	old := x.row(stream)
	if h.Revision < old.Revision || h.Revision == old.Revision && next.Digest != old.Digest {
		return ErrRollback
	}
	if h.Revision == old.Revision {
		// The original transaction already bound these releases atomically.
		pins = nil
	}
	return s.db.AcceptCommunityMaterial(ctx, hub, x.rows, &next, pins)
}

func (s *Service) get(ctx context.Context, h Hub, path string) ([]byte, error) {
	raw, _, err := s.fetch(ctx, h, path, fetchOptions{})
	return raw, err
}

type fetchOptions struct {
	old        marketstate.Stream
	pair       string
	requireTag bool
}

func (s *Service) fetch(ctx context.Context, h Hub, path string, opts fetchOptions) ([]byte, bool, error) {
	old, pair := opts.old, opts.pair
	if !s.allowed() || s.client == nil || h.Endpoint == "" {
		return nil, false, ErrOffline
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.Endpoint+"/api/v1/"+path, nil)
	if err != nil {
		return nil, false, ErrHub
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	if strings.HasPrefix(path, "releases/") {
		req.Header.Set("Cache-Control", "no-cache, no-store")
	} else if strings.HasPrefix(path, "catalog/") {
		req.Header.Set("Cache-Control", "no-cache")
	}
	if old.Revision != 0 {
		req.Header.Set("If-None-Match", `"`+old.Digest+`"`)
	}
	if pair != "" {
		req.Header.Set("X-Catalog-Check", pair)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return nil, false, ErrUnavailable
	}
	defer resp.Body.Close()
	if !s.allowed() {
		return nil, false, ErrOffline
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, false, errTooFrequent
	}
	if resp.StatusCode == http.StatusNotModified && old.Revision != 0 {
		// The cached signed expiry is immutable, including on a 304.
		if !s.now().Before(old.ExpiresAt) {
			return nil, false, ErrExpired
		}
		tags := resp.Header.Values("X-Catalog-Checked")
		etag := resp.Header.Values("ETag")
		if opts.requireTag && len(etag) == 0 || len(etag) > 1 || len(etag) == 1 && etag[0] != req.Header.Get("If-None-Match") {
			return nil, false, ErrMismatch
		}
		checked := pair != "" && len(tags) == 1 && tags[0] == pair && len(etag) == 1
		return old.SignedBytes, checked, nil
	}
	if !strings.HasPrefix(path, "catalog/") {
		switch resp.StatusCode {
		case http.StatusNotFound:
			return nil, false, errPlanMissing
		case http.StatusConflict:
			return nil, false, errReplaced
		case http.StatusGone:
			return nil, false, errDelisted
		}
	}
	limit := int64(maxDocument)
	if path == "catalog/trust.json" {
		limit = 8192
	}
	if resp.StatusCode != http.StatusOK || resp.ContentLength > limit {
		return nil, false, ErrUnavailable
	}
	if strings.HasPrefix(path, "releases/") {
		for _, age := range resp.Header.Values("Age") {
			if age != "0" {
				return nil, false, ErrUnavailable
			}
		}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(raw)) > limit || len(raw) == 0 {
		return nil, false, ErrUnavailable
	}
	return raw, false, nil
}

// Persist each verified stream independently. In particular, an index
// failure must not throw away a newly learned revocation.
func (s *Service) Refresh(ctx context.Context, hub string) error {
	_, err := s.refresh(ctx, hub)
	return err
}

// Return the earliest signed expiration so the browsing gate doesn't need
// another copy of the index. A conditional response only saves round trips:
// the signatures, active signers, expirations and stored heads still matter.
func (s *Service) refresh(ctx context.Context, hub string) (time.Time, error) {
	if !s.allowed() {
		return time.Time{}, ErrOffline
	}
	x, err := s.snapshot(ctx, hub)
	if err != nil {
		return time.Time{}, err
	}
	x, err = s.refreshStreams(ctx, x, true)
	if err != nil {
		return time.Time{}, err
	}
	now := s.now()
	if _, err = x.current(now); err != nil {
		return time.Time{}, err
	}
	if err = s.db.RecheckCommunityStreams(ctx, hub, x.rows, now); err != nil {
		return time.Time{}, err
	}
	s.checks.Store(hub, catalogCheck{digests: x.digests(), at: now})
	expires := x.keys.ExpiresAt
	for _, row := range x.rows {
		if row.ExpiresAt.Before(expires) {
			expires = row.ExpiresAt
		}
	}
	return expires, nil
}

// A release read always revalidates the two trust streams individually.
// Only a full sync can use a combined check or advance the catalog clock.
func (s *Service) refreshStreams(ctx context.Context, x snapshot, full bool) (snapshot, error) {
	streams := []string{"keys", "revocations"}
	if full {
		streams = append(streams, "index")
	}
	for _, stream := range streams {
		old := x.row(stream)
		var pair string
		if full && stream == "keys" && old.Revision != 0 {
			rev, index := x.row("revocations"), x.row("index")
			if rev.Revision != 0 && index.Revision != 0 {
				pair = `"` + rev.Digest + `", "` + index.Digest + `"`
			}
		}
		raw, checked, err := s.fetch(ctx, x.hub, "catalog/"+stream+".json", fetchOptions{old: old, pair: pair, requireTag: !full})
		if err != nil {
			return snapshot{}, err
		}
		if !s.allowed() {
			return snapshot{}, ErrOffline
		}
		if checked {
			break
		}
		if bytes.Equal(raw, old.SignedBytes) {
			if !s.now().Before(old.ExpiresAt) {
				return snapshot{}, ErrExpired
			}
			continue
		}
		// A key rotation can retire the cached withdrawal signer even when
		// the withdrawal bytes are unchanged. Never bind a new index first.
		if stream == "index" {
			if err = x.verifyWithdrawals(s.now()); err != nil {
				return snapshot{}, err
			}
		}
		accepted := s.acceptStream(ctx, x, stream, raw)
		if accepted != nil && !errors.Is(accepted, marketstate.ErrConflict) {
			return snapshot{}, accepted
		}
		latest, err := s.snapshot(ctx, x.hub.ID)
		if err != nil {
			return snapshot{}, err
		}
		// A concurrent sync can already have stored exactly this document.
		// Never silently adopt different bytes for a stream we just checked.
		if latest.row(stream).Digest != digest(raw) || stream != "keys" && latest.row("keys").Digest != x.row("keys").Digest ||
			stream == "index" && latest.row("revocations").Digest != x.row("revocations").Digest {
			return snapshot{}, marketstate.ErrConflict
		}
		x = latest
	}
	return x, nil
}

func (x snapshot) plan(now time.Time, plan, release string) (Plan, error) {
	if _, ok := x.revoked[release]; ok {
		return Plan{}, ErrRevoked
	}
	index, err := x.current(now)
	if err != nil {
		return Plan{}, err
	}
	for _, p := range index.Plans {
		if p.PlanID == plan && p.ReleaseID == release {
			return p, nil
		}
	}
	return Plan{}, ErrMismatch
}
