package marketplace

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestCommunityDeploymentTrustAndCaller(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, ":memory:")
	a := newAuthority(t)
	s := a.service(t, db)
	check(t, s.ImportKeys(ctx, "flitai", a.certificate(t, a.keys)))
	s.enabled = func() bool { t.Fatal("local review attempted online synchronization"); return false }
	p := NewPreviews(s, db, deployment.CommunityInventory{Store: db})
	raw := fixture(t, "signed/P2-R20.yaml")
	p.imports = installedOriginal{raw: raw}
	_, v, err := s.inspectOffline(ctx, "flitai", raw)
	check(t, err)
	rows, err := ic.ToFlatStoreModels(v.Catalog)
	check(t, err)
	m := v.Manifest
	saved, _, err := db.StoreCommunitySpec(store.VerifiedCommunitySpec{HubID: m.HubID, PlanID: m.PlanID, PublisherID: m.PublisherID, PublisherKind: "individual", ReleaseID: m.ReleaseID, Version: m.Version, ManifestSHA: v.ManifestSHA, Manifest: v.Envelope, ReceivedFileSHA: v.ReceivedFileSHA, Model: rows[0]})
	check(t, err)
	local, err := db.InTenant(1).DeploymentTemplate(ctx, 7, saved.TemplateID, store.CommunitySpecSource, saved.LocalSpecName, "")
	check(t, err)
	caller := deployment.Caller{Account: 7, Tenant: 1}
	request := deployment.ReviewRequest{Caller: caller, Template: local}
	review, err := p.VerifyDeployment(ctx, request)
	check(t, err)
	config, resources := digest([]byte("effective")), digest([]byte("resources"))
	ticket, err := review.DeploymentCheck(ctx, config, resources, v.Risks, nil)
	check(t, err)
	var ids []string
	for _, risk := range ticket.Risks {
		if risk.Level == "high" {
			ids = append(ids, risk.ID)
		}
	}
	slices.Sort(ids)
	confirmation := &dto.CommunityConfirmation{Token: ticket.Token, AcceptedRisks: strings.Join(ids, ",")}
	validate := func(who deployment.Caller, risks []officialspec.Exposure, want string) {
		t.Helper()
		current := review
		if who != caller {
			current, err = p.VerifyDeployment(ctx, deployment.ReviewRequest{Caller: who, Template: local})
			check(t, err)
		}
		got, err := current.DeploymentCheck(ctx, config, resources, risks, confirmation)
		if want == "" {
			if err != nil || got == nil || got.Token != "" {
				t.Fatalf("valid confirmation failed: %v", err)
			}
			return
		}
		var refusal *messages.ProductError
		if got != nil || !errors.As(err, &refusal) || refusal.Code() != want {
			t.Fatalf("expected %s, got %v", want, err)
		}
	}
	validate(caller, v.Risks, "")
	validate(deployment.Caller{Account: 8, Tenant: 1}, v.Risks, messages.ErrorCommunityPreview)
	validate(deployment.Caller{Account: 7, Tenant: 2}, v.Risks, messages.ErrorCommunityPreview)
	validate(caller, v.Risks[1:], messages.ErrorCommunityPreview)
	slices.Reverse(ids)
	confirmation.AcceptedRisks = strings.Join(ids, ",")
	validate(caller, v.Risks, messages.ErrorCommunityRisks)
	slices.Sort(ids)
	confirmation.AcceptedRisks = strings.Join(ids, ",")
	preview, err := p.Offline(ctx, Viewer{Account: 7, Tenant: 1}, raw)
	check(t, err)
	confirmation.Token = preview.Token
	validate(caller, v.Risks, messages.ErrorCommunityPreview)
	confirmation.Token = ticket.Token

	// A withdrawal arriving while scheduling invalidates both the in-flight
	// review and every subsequent attempt to resolve the same signed bytes.
	check(t, s.ImportRevocations(ctx, m.HubID, a.revocations(t, 1, []Revocation{{PlanID: m.PlanID, ReleaseID: m.ReleaseID, Reason: "withdrawn", RevokedAt: testNow}})))
	validate(caller, v.Risks, messages.ErrorCommunityChanged)
	var refusal *messages.ProductError
	if _, err = p.VerifyDeployment(ctx, request); !errors.As(err, &refusal) || refusal.Code() != messages.ErrorCommunityRevoked {
		t.Fatalf("withdrawal ignored: %v", err)
	}
}
