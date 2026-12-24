package marketplace

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

type previewComparison struct {
	PreviewStore
	current marketstate.CommunityComparison
	change  bool
}

func (c *previewComparison) CommunityComparison(context.Context, string, string, string, string) (*marketstate.CommunityComparison, error) {
	row := c.current
	if c.change {
		c.current.Revision++
	}
	return &row, nil
}

func testOnlinePreview(t *testing.T, p *Previews, d dto.CommunityPlanDetail) {
	ctx := t.Context()
	access := dto.CommunityCatalogAccess{Manage: true, Deploy: true, Nodes: true, Images: true, Models: true}
	ref := d.CommunityRelease
	for _, tc := range []struct {
		hub, id string
		manage  bool
		code    string
	}{
		{ref.Hub, ref.ReleaseID, false, messages.ErrorCommunityForbidden},
		{"", ref.ReleaseID, true, messages.ErrorCommunityRequest},
		{"other", ref.ReleaseID, true, messages.ErrorCommunityUntrusted},
		{ref.Hub, "old", true, messages.ErrorCommunityChanged},
	} {
		bad := ref
		bad.Hub, bad.ReleaseID = tc.hub, tc.id
		preview, _, err := p.PreviewOnline(ctx, 3, 1, bad, dto.CommunityCatalogAccess{Manage: tc.manage})
		checkCatalogError(t, err, tc.code)
		if preview.PreviewToken != "" {
			t.Fatal("untrusted or unauthorized preview")
		}
	}
	out, revision, err := p.PreviewOnline(ctx, 3, 1, ref, access)
	check(t, err)
	if out.CommunityPlan != d.CommunityPlan || !slices.Equal(out.Risks, d.Risks) || !slices.Equal(out.Files, d.Files) || !slices.Equal(out.Diff, d.Diff) ||
		!out.CanImport || out.CanDeploy || !slices.Contains(out.Blockers, messages.ErrorCommunityImage) || !slices.Contains(out.Blockers, messages.ErrorCommunityWeights) ||
		revision != 0 || out.ExpectedLocalReleaseID != nil || !out.ExpiresAt.Equal(testNow.Add(5*time.Minute)) {
		t.Fatalf("inconsistent online checks: %v", out.Blockers)
	}
	locator, token, ok := strings.Cut(out.PreviewToken, ".")
	raw, err := decode64(locator)
	check(t, err)
	var parsed dto.CommunityRelease
	check(t, json.Unmarshal(raw, &parsed))
	x, err := p.catalog.snapshot(ctx, ref.Hub)
	check(t, err)
	evidence := checkedRelease{CommunityPlanDetail: d, signed: fixture(t, "signed/"+vectors(t)[1].Detail)}
	b := evidence.binding(3, 1, x)
	if !ok || parsed != ref || !p.valid(token, b) || p.valid(out.PreviewToken, b) {
		t.Fatal("unexpected ticket framing")
	}
	for _, mutate := range []func(*ticketBinding){
		func(b *ticketBinding) { b.Account++ }, func(b *ticketBinding) { b.Tenant++ }, func(b *ticketBinding) { b.Release = "other" },
		func(b *ticketBinding) { b.FileSHA = "" }, func(b *ticketBinding) { b.Risks = "" }, func(b *ticketBinding) { b.Revision++ },
		func(b *ticketBinding) { b.Mode = "offline" }, func(b *ticketBinding) { b.Revocations++ }, func(b *ticketBinding) { b.Index++ },
	} {
		changed := b
		mutate(&changed)
		if p.valid(token, changed) {
			t.Fatal("binding bypass")
		}
	}
	db := &previewComparison{PreviewStore: p.db}
	defer func() { p.db = db.PreviewStore }()
	p.db = db
	db.current.CommunityCurrent = marketstate.CommunityCurrent{PublisherID: d.PublisherID, PublisherKind: "individual", ModelKey: d.ModelKey, CopyID: "C7", Revision: 7, ReleaseID: "old", Version: "v0"}
	db.current.WeightSources = `[{"provider":"huggingface","repo_id":"org/model","revision":"1234567890AB"}]`
	db.current.Args = `["--max-model-len","8192"]`
	updated, revision, err := p.PreviewOnline(ctx, 3, 1, ref, access)
	check(t, err)
	if revision != 7 || updated.ExpectedLocalReleaseID == nil || *updated.ExpectedLocalReleaseID != "old" || !slices.Contains(updated.Diff, dto.CommunityDifference{Field: "context_length", From: "8192", To: "32768"}) {
		t.Fatalf("missing signed changes: %+v", updated.Diff)
	}
	if !slices.Contains(updated.Diff, dto.CommunityDifference{Field: "weights", From: "huggingface:org/model@1234567890", To: d.Weights}) {
		t.Fatal("missing weights change")
	}
	db.change = true
	_, _, err = p.PreviewOnline(ctx, 3, 1, ref, access)
	checkCatalogError(t, err, messages.ErrorCommunityChanged)
	db.change = false
	db.current.ReleaseID = ref.ReleaseID
	db.current.ManifestSHA = "conflicting"
	_, _, err = p.PreviewOnline(ctx, 3, 1, ref, access)
	checkCatalogError(t, err, messages.ErrorCommunityChanged)
	db.current.ManifestSHA = d.ManifestSHA
	same, _, err := p.PreviewOnline(ctx, 3, 1, ref, access)
	check(t, err)
	if same.ExpectedLocalReleaseID == nil || *same.ExpectedLocalReleaseID != ref.ReleaseID || len(same.Diff) != 0 {
		t.Fatal("same release suggested replacement")
	}
}
