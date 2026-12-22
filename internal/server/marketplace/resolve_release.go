package marketplace

import (
	"context"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

// Only exact, current catalog hits have an index row. A direct read carries
// its own check time and trust evidence, never a synthesized catalog entry.
type verifiedRelease struct {
	detail     Detail
	indexed    *Plan
	display    *dto.CommunityDisplay
	trust      snapshot
	verifiedAt time.Time
}

// A normally expired index can still identify a conflict. Verify its original
// signature and head even though it can no longer authorize a catalog read.
func (x snapshot) releaseRow(now time.Time, ref dto.CommunityRelease) (*Plan, bool, error) {
	if _, revoked := x.revoked[ref.ReleaseID]; revoked {
		return nil, false, ErrRevoked
	}
	i := x.row("index")
	if i.Revision == 0 {
		return nil, false, nil
	}
	at := now
	expired := !now.Before(i.ExpiresAt)
	if expired || !now.Before(x.keys.ExpiresAt) {
		at = i.VerifiedAt
		if at.IsZero() || !at.Before(i.ExpiresAt) || at.After(now) {
			return nil, false, ErrMismatch
		}
	}
	index, err := x.decodeIndex(i.SignedBytes, at)
	if err != nil {
		return nil, false, err
	}
	if !x.matches(i, index.head) {
		return nil, false, ErrMismatch
	}
	row, err := index.lookup(ref)
	return row, !expired && row != nil && row.ReleaseID == ref.ReleaseID, err
}

// Return the previous row only as an identity constraint. A known release
// belonging to another plan is never eligible for a direct read.
func (index planIndex) lookup(ref dto.CommunityRelease) (*Plan, error) {
	var row *Plan
	wrongPlan := false
	for i := range index.Plans {
		p := &index.Plans[i]
		if p.PlanID == ref.PlanID {
			row = p
		} else if p.ReleaseID == ref.ReleaseID {
			wrongPlan = true
		}
	}
	if wrongPlan {
		if row == nil {
			return nil, errPlanMissing
		}
		return nil, errReplaced
	}
	return row, nil
}

func (x snapshot) checkReleaseTrust(now time.Time, release string) error {
	if _, revoked := x.revoked[release]; revoked {
		return ErrRevoked
	}
	if err := x.trusted(now); err != nil {
		return err
	}
	return x.verifyWithdrawals(now)
}

type releaseOptions struct {
	account uint
	display bool
	refresh func(context.Context, string) error
	// Only a verified ticket can pin a confirmation path. Browsing and
	// preview always select the path from local evidence.
	confirmation string
}

// Decide from authenticated local evidence before touching the catalog sync
// gate. Once the path is chosen a verification failure never changes it.
func (s *Service) resolveRelease(ctx context.Context, ref dto.CommunityRelease, opts releaseOptions) (verifiedRelease, error) {
	var zero verifiedRelease
	if !s.allowed() {
		return zero, ErrOffline
	}
	if !idPattern.MatchString(ref.PlanID) || !idPattern.MatchString(ref.ReleaseID) {
		return zero, ErrMismatch
	}
	x, err := s.snapshot(ctx, ref.Hub)
	if err != nil {
		return zero, err
	}
	row, exact, err := x.releaseRow(s.now(), ref)
	if err != nil {
		return zero, err
	}
	pin, err := s.db.CommunityReleaseBinding(ctx, ref.Hub, ref.PlanID, ref.ReleaseID)
	if err != nil {
		return zero, err
	}
	if pin != "" && row != nil && row.ReleaseID == ref.ReleaseID && pin != row.ManifestSHA {
		return zero, marketstate.ErrConflict
	}
	switch opts.confirmation {
	case dto.CommunityResolutionRelease:
		// A new index row constrains identity, but cannot replace the
		// independent current-release proof on which the user decided.
		exact = false
	case dto.CommunityResolutionCatalog:
		if !exact {
			return zero, marketstate.ErrPreview
		}
	case "":
	default:
		return zero, marketstate.ErrPreview
	}
	if exact {
		if opts.refresh != nil {
			if err = opts.refresh(ctx, ref.Hub); err != nil {
				return zero, err
			}
			x, err = s.snapshot(ctx, ref.Hub)
			if err != nil {
				return zero, err
			}
		}
		current, err := x.selected(s.now(), ref)
		if err != nil {
			return zero, err
		}
		var raw []byte
		if s.bundle != nil {
			raw = s.bundle.manifest(ref.ReleaseID)
		} else {
			raw, err = s.get(ctx, x.hub, "releases/"+ref.ReleaseID+"/manifest.json")
		}
		if err != nil {
			return zero, err
		}
		d, err := x.detail(s.now(), current, raw)
		if err != nil {
			return zero, err
		}
		if !d.agrees(*row) {
			return zero, ErrMismatch
		}
		v := verifiedRelease{detail: d, indexed: &current, trust: x, verifiedAt: x.row("index").VerifiedAt}
		return v, nil
	}
	if s.client == nil || x.hub.Endpoint == "" {
		if i := x.row("index"); i.Revision != 0 && !s.now().Before(i.ExpiresAt) {
			return zero, ErrExpired
		}
		return zero, ErrOffline
	}
	key := releaseReadKey{CommunityRelease: ref, display: opts.display, confirm: opts.confirmation != ""}
	v, err := s.readRelease(ctx, key, opts.account, func(child context.Context) (verifiedRelease, error) {
		return s.liveRelease(child, x, ref, opts.display)
	})
	if err != nil {
		return zero, err
	}
	if err = v.detail.checkBinding(row, pin); err != nil {
		return zero, err
	}
	return v, nil
}

// Recheck the two independently fetched streams and the local binding before
// requesting any optional display data. No user state enters this read.
func (s *Service) liveRelease(ctx context.Context, prior snapshot, ref dto.CommunityRelease, display bool) (verifiedRelease, error) {
	var zero verifiedRelease
	x, err := s.refreshStreams(ctx, prior, false)
	if err != nil {
		return zero, err
	}
	if err = x.checkReleaseTrust(s.now(), ref.ReleaseID); err != nil {
		return zero, err
	}
	raw, err := s.get(ctx, x.hub, "releases/"+ref.ReleaseID+"/manifest.json")
	if err != nil {
		return zero, err
	}
	latest, err := s.snapshot(ctx, ref.Hub)
	if err != nil {
		return zero, err
	}
	now := s.now()
	if err = latest.checkReleaseTrust(now, ref.ReleaseID); err != nil {
		return zero, err
	}
	if !latest.sameReleaseTrust(x) {
		return zero, marketstate.ErrConflict
	}
	d, err := latest.signedDetail(now, ref.PlanID, ref.ReleaseID, raw)
	if err != nil {
		return zero, err
	}
	if err = s.checkLocalRelease(ctx, latest, now, ref, d); err != nil {
		return zero, err
	}
	v := verifiedRelease{detail: d, trust: latest, verifiedAt: now.UTC()}
	if display {
		v.display, err = s.display(ctx, latest.hub, d)
		if err != nil {
			return zero, err
		}
	}
	return v, nil
}

func (x snapshot) sameReleaseTrust(other snapshot) bool {
	return x.row("keys").Digest == other.row("keys").Digest && x.row("revocations").Digest == other.row("revocations").Digest
}

func (d Detail) checkBinding(row *Plan, pin string) error {
	if pin != "" && pin != d.ManifestSHA {
		return marketstate.ErrConflict
	}
	if row != nil && (row.PublisherID != d.PublisherID || row.Source != d.Source || row.ModelKey != d.ModelKey ||
		row.ReleaseID == d.ReleaseID && !d.agrees(*row)) {
		return ErrMismatch
	}
	return nil
}

func (s *Service) checkLocalRelease(ctx context.Context, x snapshot, now time.Time, ref dto.CommunityRelease, d Detail) error {
	row, _, err := x.releaseRow(now, ref)
	if err != nil {
		return err
	}
	pin, err := s.db.CommunityReleaseBinding(ctx, ref.Hub, ref.PlanID, ref.ReleaseID)
	if err != nil {
		return err
	}
	return d.checkBinding(row, pin)
}

// A new withdrawal, rotation or conflicting binding during network or local
// inventory work invalidates the result. Catalog reads also pin the index.
func (s *Service) recheckRelease(ctx context.Context, ref dto.CommunityRelease, v verifiedRelease) (verifiedRelease, error) {
	var zero verifiedRelease
	if !s.allowed() {
		return zero, ErrOffline
	}
	x, err := s.snapshot(ctx, ref.Hub)
	if err != nil {
		return zero, err
	}
	now := s.now()
	if err = x.checkReleaseTrust(now, ref.ReleaseID); err != nil {
		return zero, err
	}
	if v.indexed != nil {
		if x.row("index").Digest != v.trust.row("index").Digest {
			return zero, errReplaced
		}
		if _, err = x.selected(now, ref); err != nil {
			return zero, err
		}
	} else {
		if !x.sameReleaseTrust(v.trust) {
			return zero, marketstate.ErrConflict
		}
		// The digest table is independent of the three signed streams.
		// Recheck it even if no catalog work ran during this request.
		if x.row("index").Digest != v.trust.row("index").Digest {
			err = s.checkLocalRelease(ctx, x, now, ref, v.detail)
		} else {
			var pin string
			pin, err = s.db.CommunityReleaseBinding(ctx, ref.Hub, ref.PlanID, ref.ReleaseID)
			if err == nil {
				err = v.detail.checkBinding(nil, pin)
			}
		}
		if err != nil {
			return zero, err
		}
	}
	if v.detail, err = x.signedDetail(now, ref.PlanID, ref.ReleaseID, v.detail.Signed); err != nil {
		return zero, err
	}
	v.trust = x
	return v, nil
}
