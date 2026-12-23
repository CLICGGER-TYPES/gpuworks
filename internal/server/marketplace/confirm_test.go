package marketplace

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

// Observe the last check before publishing any files, then simulate a failure
// at that boundary. A subsequent withdrawal must take effect without restart.
type failingPublication struct {
	db     *store.Store
	guards []marketstate.ImportGuard
}

func (f *failingPublication) Lookup(ctx context.Context, a marketstate.Attempt, now time.Time) (*marketstate.ImportResult, error) {
	return f.db.InTenant(store.TenantID(a.Tenant)).CommunityImportResult(ctx, a, now)
}

func (f *failingPublication) Save(_ context.Context, g marketstate.ImportGuard, _ Verified, _ fs.FS, _ []byte, _ func() time.Time) (marketstate.ImportResult, error) {
	f.guards = append(f.guards, g)
	return marketstate.ImportResult{}, fs.ErrPermission
}

func TestConfirmationRechecksTrustBeforePublishing(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, ":memory:")
	a := newAuthority(t)
	s := a.service(t, db)
	// Trust expires sooner than the pending preview.
	a.keys.ExpiresAt = testNow.Add(time.Minute)
	check(t, s.ImportKeys(ctx, "flitai", a.certificate(t, a.keys)))
	s.enabled = func() bool { t.Fatal("offline import consulted network policy"); return true }
	p := NewPreviews(s, db, deployment.CommunityInventory{Store: db})
	target := &failingPublication{db: db}
	p.imports = target
	data := fixture(t, "signed/P1-R12.gpuworks-catalog.tar.gz")
	viewer := Viewer{Account: 7, Tenant: 1}
	preview, err := p.Offline(ctx, viewer, data)
	check(t, err)
	in := dto.CommunityImport{PreviewToken: preview.Token, AcceptedRiskIDs: []string{}, Intent: "import_only"}
	assertRefusal := func(who Viewer, want string) {
		t.Helper()
		body, err := json.Marshal(in)
		check(t, err)
		got, err := p.ConfirmFile(ctx, who.Account, who.Tenant, false, "retry", "", body, data)
		var refusal *messages.ProductError
		if !errors.As(err, &refusal) || refusal.Code() != want || got.CopyID != "" {
			t.Fatalf("want %s, got %+v, %v", want, got, err)
		}
	}
	assertRefusal(Viewer{Account: 8, Tenant: 1}, messages.ErrorCommunityPreview)
	assertRefusal(Viewer{Account: 7, Tenant: 2}, messages.ErrorCommunityPreview)
	in.AcceptedRiskIDs = []string{"extra"}
	assertRefusal(viewer, messages.ErrorCommunityRisks)
	in.AcceptedRiskIDs = []string{}
	assertRefusal(viewer, messages.ErrorCommunityRisks) // the attachment needs consent
	for _, r := range preview.Risks {
		in.AcceptedRiskIDs = append(in.AcceptedRiskIDs, r.ID)
	}
	in.Intent = "configure"
	assertRefusal(viewer, messages.ErrorCommunityBlocked)
	if len(target.guards) != 0 {
		t.Fatal("invalid confirmation attempted to publish")
	}
	in.Intent = "import_only"
	assertRefusal(viewer, messages.ErrorCommunityUnavailable)
	if len(target.guards) != 1 || !target.guards[0].ExpiresAt.Equal(a.keys.ExpiresAt) || target.guards[0].Next != "copies" {
		t.Fatal("publication did not honor the short trust deadline")
	}
	m := preview.Manifest
	check(t, s.ImportRevocations(ctx, m.HubID, a.revocations(t, 1, []Revocation{
		{PlanID: m.PlanID, ReleaseID: m.ReleaseID, Reason: "withdrawn", RevokedAt: testNow},
	})))
	assertRefusal(viewer, messages.ErrorCommunityRevoked)
	if len(target.guards) != 1 {
		t.Fatal("published a withdrawn release")
	}
}
