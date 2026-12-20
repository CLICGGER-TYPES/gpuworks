package store

import (
	"errors"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

func TestCommunityImportGuardAndOwner(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	ctx := t.Context()
	now := time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	owner := s.InTenant(1)
	in := communityInput("P1", "R12")
	attempt := marketstate.Attempt{Tenant: 1, Account: 2, Key: "a", RequestSHA: "request", TicketHash: "unused", HubID: in.HubID, PlanID: in.PlanID}
	g := marketstate.ImportGuard{Attempt: attempt, Trust: marketstate.LocalTrust, Next: "copies", ExpiresAt: now.Add(5 * time.Minute),
		Target: marketstate.Binding{HubID: in.HubID, ReleaseID: in.ReleaseID, ManifestSHA: in.ManifestSHA}}
	advance := func(stream string, revision int64) {
		t.Helper()
		head := marketstate.Stream{HubID: in.HubID, Stream: stream, Revision: revision, Digest: stream, SignedBytes: []byte("fixture"), VerifiedAt: now, ExpiresAt: now.Add(48 * time.Hour)}
		if err := s.AcceptCommunityMaterial(ctx, in.HubID, g.Streams, &head, nil); err != nil {
			t.Fatal(err)
		}
	}
	refresh := func() {
		t.Helper()
		var err error
		g.Streams, err = s.CommunityStreams(ctx, in.HubID)
		if err != nil {
			t.Fatal(err)
		}
	}
	advance("keys", 1)
	refresh()
	// A list may appear for the first time, then advance between the
	// preflight and the commit. Neither stale snapshot authorizes a write.
	for _, change := range []struct {
		name string
		rev  int64
	}{{"revocations", 1}, {"revocations", 2}, {"keys", 2}} {
		advance(change.name, change.rev)
		if _, err := owner.CommitCommunityImport(ctx, g, in, clock); !errors.Is(err, ErrCommunityConflict) {
			t.Fatalf("accepted changed stream: %v", err)
		}
		refresh()
	}
	n := 0
	_, err := owner.CommitCommunityImport(ctx, g, in, func() time.Time {
		n++
		if n == 1 {
			return now
		}
		return g.ExpiresAt
	})
	if !errors.Is(err, marketstate.ErrPreview) {
		t.Fatalf("accepted expired ticket: %v", err)
	}
	if copies, err := s.CommunityCopies(ctx); err != nil || len(copies) != 0 {
		t.Fatal("partial write")
	}
	first, err := owner.CommitCommunityImport(ctx, g, in, clock)
	if err != nil || first.Reused || first.CopyID == "" {
		t.Fatal("first import", err)
	}
	if retry, err := owner.CommitCommunityImport(ctx, g, in, clock); err != nil || retry != first {
		t.Fatal("transaction retry", err)
	}
	for _, who := range []marketstate.Attempt{
		{Tenant: 2, Account: 2, Key: "a", RequestSHA: "request", TicketHash: "unused", HubID: in.HubID, PlanID: in.PlanID},
		{Tenant: 1, Account: 3, Key: "a", RequestSHA: "request", TicketHash: "unused", HubID: in.HubID, PlanID: in.PlanID},
	} {
		if result, err := s.InTenant(TenantID(who.Tenant)).CommunityImportResult(ctx, who, now); err != nil || result != nil {
			t.Fatal("cross-owner retry", err)
		}
	}
	other := g
	other.Key = "new"
	if _, err = owner.CommitCommunityImport(ctx, other, in, clock); !errors.Is(err, marketstate.ErrConsumed) {
		t.Fatalf("ticket replay: %v", err)
	}
	other.TicketHash = "new"
	if _, err = owner.CommitCommunityImport(ctx, other, in, clock); !errors.Is(err, marketstate.ErrRevision) {
		t.Fatalf("concurrent first import: %v", err)
	}
	other.Revision = 1
	in.ExpectedRevision = 1
	other.CopyID = first.CopyID
	other.PreviousRelease = "different"
	if _, err = owner.CommitCommunityImport(ctx, other, in, clock); !errors.Is(err, marketstate.ErrRevision) {
		t.Fatalf("wrong current ID: %v", err)
	}
	other.PreviousRelease = first.ReleaseID
	other.CopyID = "another-copy"
	if _, err = owner.CommitCommunityImport(ctx, other, in, clock); !errors.Is(err, marketstate.ErrRevision) {
		t.Fatalf("wrong copy: %v", err)
	}
	now = now.Add(24 * time.Hour)
	if got, err := owner.CommunityImportResult(ctx, attempt, now); err != nil || got != nil {
		t.Fatal("idempotency result did not expire", err)
	}
	other.CopyID = first.CopyID
	other.Key = g.Key
	other.ExpiresAt = now.Add(time.Minute)
	other.RequestSHA = "fresh"
	if result, err := owner.CommitCommunityImport(ctx, other, in, clock); err != nil || !result.Reused || result.CopyID != first.CopyID {
		t.Fatal("could not reuse expired key with a fresh preview", err)
	}
}

func TestCommunityReleaseImportPreconditions(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	ctx := t.Context()
	now := time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	owner := s.InTenant(1)
	in := communityInput("P1", "R12")
	target := marketstate.Binding{HubID: in.HubID, ReleaseID: in.ReleaseID, ManifestSHA: in.ManifestSHA}
	guard := marketstate.ImportGuard{
		Attempt: marketstate.Attempt{Tenant: 1, Account: 2, Key: "a", RequestSHA: "request", TicketHash: "unused", HubID: in.HubID, PlanID: in.PlanID},
		Trust:   marketstate.ReleaseTrust, Target: target, Next: "copies", ExpiresAt: now.Add(5 * time.Minute),
	}
	heads := func() []marketstate.Stream {
		t.Helper()
		result, err := s.CommunityStreams(ctx, in.HubID)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	advance := func(name string, revision int64, pins ...marketstate.Binding) {
		t.Helper()
		head := marketstate.Stream{HubID: in.HubID, Stream: name, Revision: revision, Digest: name, SignedBytes: []byte("fixture"), VerifiedAt: now, ExpiresAt: now.Add(time.Hour)}
		if err := s.AcceptCommunityMaterial(ctx, in.HubID, heads(), &head, pins); err != nil {
			t.Fatal(err)
		}
	}
	reject := func(g marketstate.ImportGuard) {
		t.Helper()
		if _, err := owner.CommitCommunityImport(ctx, g, in, clock); !errors.Is(err, ErrCommunityConflict) {
			t.Fatalf("invalid evidence accepted: %v", err)
		}
		if got, err := owner.CommunityImportResult(ctx, guard.Attempt, now); err != nil || got != nil {
			t.Fatal("failed commit consumed the ticket")
		}
	}
	advance("keys", 1)
	guard.Streams = heads()
	reject(guard) // online release cannot use the offline stale-list policy
	advance("revocations", 1)
	guard.Streams = heads()
	for _, name := range []string{"keys", "revocations"} {
		advance(name, 2)
		reject(guard)
		guard.Streams = heads()
	}
	for _, change := range []func(*marketstate.ImportGuard){
		func(g *marketstate.ImportGuard) { g.Trust = marketstate.CatalogTrust },
		func(g *marketstate.ImportGuard) { g.Trust = 0 },
		func(g *marketstate.ImportGuard) { g.Next = "configure" },
		func(g *marketstate.ImportGuard) { g.Target.ReleaseID = "other" },
		func(g *marketstate.ImportGuard) { g.Target.ManifestSHA = "other" },
		func(g *marketstate.ImportGuard) { g.Streams[0].Digest = "changed" },
		func(g *marketstate.ImportGuard) { g.Streams[1].Digest = "changed" },
		func(g *marketstate.ImportGuard) { g.Streams[1] = g.Streams[0] },
	} {
		invalid := guard
		invalid.Streams = heads()
		change(&invalid)
		reject(invalid)
	}
	if pin, err := s.CommunityReleaseBinding(ctx, in.HubID, in.PlanID, in.ReleaseID); err != nil || pin != "" {
		t.Fatal("failed commit left a release binding")
	}
	// An index arriving between the final check and the transaction can
	// veto an inconsistent release, even when both trust streams still match.
	conflict := target
	conflict.ManifestSHA = "different"
	advance("index", 1, conflict)
	reject(guard)
	if copies, err := s.CommunityCopies(ctx); err != nil || len(copies) != 0 {
		t.Fatal("conflicting release created a copy")
	}
}
