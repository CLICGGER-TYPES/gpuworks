package marketplace

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

func TestReleasePreviewWithoutCatalog(t *testing.T) {
	ctx, l := t.Context(), newReleaseLab(t)
	p := l.p
	for _, v := range vectors(t) {
		ref := dto.CommunityRelease{Hub: l.ref.Hub, PlanID: v.Plan, ReleaseID: v.Release}
		before := len(l.requests())
		out, rev, err := p.PreviewOnline(ctx, 3, 1, ref, dto.CommunityCatalogAccess{Manage: true, Deploy: true})
		check(t, err)
		want := []string{keysPath, revPath, "/api/v1/releases/" + v.Release + "/manifest.json"}
		if !slices.Equal(l.requests()[before:], want) || out.CommunityRelease != ref || rev != 0 || out.ExpectedLocalReleaseID != nil ||
			out.PreviewToken == "" || out.ResolutionSource != "release" || !out.CanImport || out.CanDeploy || out.RevocationsStale ||
			!slices.Equal(out.Blockers, []string{"REQUIREMENT_UNKNOWN"}) || out.LastVerifiedAt == nil || !out.LastVerifiedAt.Equal(testNow) {
			t.Fatalf("unexpected review %s, %v, %v", v.Plan, l.requests()[before:], out.Blockers)
		}
		pin, err := p.db.CommunityReleaseBinding(ctx, ref.Hub, ref.PlanID, ref.ReleaseID)
		check(t, err)
		if pin != "" {
			t.Fatal("preview wrote a binding")
		}
	}
	copies, err := p.db.CommunityCopies(ctx)
	check(t, err)
	x, err := p.catalog.snapshot(ctx, "flitai")
	check(t, err)
	if len(copies) != 0 || x.row("index").Revision != 0 {
		t.Fatal("preview wrote a copy or catalog")
	}
	if _, ok := p.catalog.checks.Load("flitai"); ok {
		t.Fatal("preview advanced catalog time")
	}
}

func TestReleasePreviewBindingAndOldIndex(t *testing.T) {
	ctx, l := t.Context(), newReleaseLab(t)
	l.seed(t, func(i *planIndex) {
		for n := range i.Plans {
			if i.Plans[n].PlanID == l.ref.PlanID {
				i.Plans[n].ReleaseID = "old"
				i.Plans[n].Engine = "old"
			}
		}
		i.ExpiresAt = testNow.Add(time.Second)
	})
	db := &previewComparison{PreviewStore: l.p.db}
	db.current.CommunityCurrent = marketstate.CommunityCurrent{
		PublisherID: "fixture-tensor-notes", PublisherKind: "individual", ModelKey: "qwen/qwen3-8b",
		CopyID: "existing", OriginalSpecName: "previous", Revision: 7, ReleaseID: "old", Version: "v0.9",
	}
	l.p.db = db
	access := dto.CommunityCatalogAccess{Manage: true}
	out, rev, err := l.p.PreviewOnline(ctx, 7, 2, l.ref, access)
	check(t, err)
	if rev != 7 || out.ExpectedLocalReleaseID == nil || *out.ExpectedLocalReleaseID != "old" || len(out.Diff) == 0 ||
		!out.ExpiresAt.Equal(testNow.Add(5*time.Minute)) || !slices.Contains(out.Blockers, messages.ErrorCommunityDeploy) ||
		slices.Contains(l.requests(), indexPath) {
		t.Fatal("used old index for preview or lost local state")
	}
	loc, token, err := parseLocator(out.PreviewToken)
	check(t, err)
	if loc.Resolution != "release" || !l.p.valid(loc.Proof, loc.binding(7, 2, token)) {
		t.Fatal("missing authenticated source")
	}
	loc.Resolution = "catalog"
	if l.p.valid(loc.Proof, loc.binding(7, 2, token)) {
		t.Fatal("switched path")
	}
	current, err := l.p.planDetail(ctx, l.ref, access, releaseOptions{})
	check(t, err)
	b := current.binding(7, 2, current.trust)
	if b.Index != 0 || b.StreamDigests[2] != "" || b.StreamDigests[0] == "" || b.StreamDigests[1] == "" ||
		!l.p.valid(token, b) {
		t.Fatal("invalid two-stream ticket")
	}
	for _, change := range []func(*ticketBinding){
		func(b *ticketBinding) { b.Account++ }, func(b *ticketBinding) { b.Tenant++ },
		func(b *ticketBinding) { b.Resolution = "catalog" }, func(b *ticketBinding) { b.Mode = "offline" },
		func(b *ticketBinding) { b.Release = "other" }, func(b *ticketBinding) { b.Plan = "other" },
		func(b *ticketBinding) { b.FileSHA = "" }, func(b *ticketBinding) { b.ManifestSHA = "" },
		func(b *ticketBinding) { b.DetailSHA = "" }, func(b *ticketBinding) { b.Risks = "" },
		func(b *ticketBinding) { b.Comparison = "" }, func(b *ticketBinding) { b.Previous = "" },
		func(b *ticketBinding) { b.Copy = "" }, func(b *ticketBinding) { b.Revision++ },
		func(b *ticketBinding) { b.Keys++ }, func(b *ticketBinding) { b.Revocations++ },
		func(b *ticketBinding) { b.StreamDigests[0] = "" }, func(b *ticketBinding) { b.StreamDigests[1] = "" },
	} {
		changed := b
		change(&changed)
		if l.p.valid(token, changed) {
			t.Fatal("ticket accepted changed evidence")
		}
	}
	db.change = true
	invalid, _, err := l.p.PreviewOnline(ctx, 7, 2, l.ref, access)
	checkCatalogError(t, err, messages.ErrorCommunityChanged)
	if invalid.PreviewToken != "" {
		t.Fatal("preview survived a concurrent edit")
	}
}

func TestReleasePreviewDeadlineAndDenials(t *testing.T) {
	ctx, l := t.Context(), newReleaseLab(t)
	var access dto.CommunityCatalogAccess
	_, _, err := l.p.PreviewOnline(ctx, 7, 2, l.ref, access)
	checkCatalogError(t, err, messages.ErrorCommunityForbidden)
	if len(l.requests()) != 0 {
		t.Fatal("reader reached Hub")
	}
	access.Manage = true
	deadline := testNow.Add(92 * time.Second)
	for i, k := range l.a.keys.Keys {
		if k.Purpose == detailPurpose {
			l.a.keys.Keys[i].ExpiresAt = deadline
		}
	}
	cert := l.a.certificate(t, l.a.keys)
	l.hook.Store(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != keysPath {
			return false
		}
		_, _ = w.Write(cert)
		return true
	})
	out, _, err := l.p.PreviewOnline(ctx, 7, 2, l.ref, access)
	check(t, err)
	if !out.ExpiresAt.Equal(deadline) {
		t.Fatal("ignored detail signer deadline", out.ExpiresAt)
	}
	loc, token, err := parseLocator(out.PreviewToken)
	check(t, err)
	l.p.catalog.now = func() time.Time { return deadline }
	if l.p.valid(loc.Proof, loc.binding(7, 2, token)) {
		t.Fatal("expired ticket still valid")
	}
}

func TestReleasePreviewRechecksWhileDisplayIsPending(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	l := newReleaseLab(t)
	started := make(chan struct{})
	l.hook.Store(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/display") {
			return false
		}
		close(started)
		<-r.Context().Done()
		return true
	})
	done := make(chan struct{})
	go func() { defer close(done); _, _ = l.p.PlanDetail(ctx, l.ref, dto.CommunityCatalogAccess{Account: 7}) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	l.hook.Store(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != l.manifest {
			return false
		}
		w.WriteHeader(http.StatusGone)
		return true
	})
	out, _, err := l.p.PreviewOnline(ctx, 7, 2, l.ref, dto.CommunityCatalogAccess{Manage: true})
	cancel()
	<-done
	checkCatalogError(t, err, messages.ErrorCommunityDelisted)
	if out.PreviewToken != "" || len(l.requests()) != 7 {
		t.Fatal("reused a stale in-flight detail", l.requests())
	}
}
