package marketplace

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

// Exercise the final verification and staging boundary with the actual signed
// originals, including an official archive. The publication fault deliberately
// leaves the store empty so each subsequent check starts without a local copy.
func TestReleaseImportOriginals(t *testing.T) {
	ctx, l := t.Context(), newReleaseLab(t)
	p := l.p
	target := &failingPublication{db: p.db.(*store.Store)}
	p.imports = target
	access := dto.CommunityCatalogAccess{Account: 7, Manage: true}
	who := Viewer{Account: access.Account, Tenant: 1}
	for _, v := range vectors(t) {
		t.Run(v.Name, func(t *testing.T) {
			ref := dto.CommunityRelease{Hub: l.ref.Hub, PlanID: v.Plan, ReleaseID: v.Release}
			d, err := p.planDetail(ctx, ref, access, releaseOptions{confirmation: dto.CommunityResolutionRelease})
			check(t, err)
			b := d.binding(who.Account, who.Tenant, d.trust)
			in := dto.CommunityImport{Intent: "import_only", AcceptedRiskIDs: []string{}}
			raw := fixture(t, "signed/"+v.Artifact)
			a, err := splitArtifact(raw)
			check(t, err)
			original, err := d.trust.verifyArtifact(testNow, a, raw)
			check(t, err)
			for _, r := range original.Risks {
				if r.Level == "high" {
					in.AcceptedRiskIDs = append(in.AcceptedRiskIDs, r.ID)
				}
			}
			slices.Sort(in.AcceptedRiskIDs)
			save := func(data []byte) error {
				attempt := newAttempt(who, ref.Hub, ref.PlanID, "key", "", in, nil)
				_, err := p.saveOnline(ctx, d, data, attempt, who, in, b, testNow.Add(time.Minute), &sync.Mutex{})
				return err
			}
			before := len(target.guards)
			checkCatalogError(t, save(raw[1:]), messages.ErrorCommunityUntrusted)
			if d.Source == "official" {
				trust := d.trust
				trust.hub.Official = nil
				detail, err := trust.signedDetail(testNow, ref.PlanID, ref.ReleaseID, d.signed)
				check(t, err)
				if _, _, err = trust.verifyDelivery(testNow, nil, detail, raw, v.FileSHA); err == nil {
					t.Fatal("official artifact accepted without independent trust")
				}
			}
			checkCatalogError(t, save(raw), messages.ErrorCommunityUnavailable)
			if len(target.guards) != before+1 {
				t.Fatal("only the verified original may be staged")
			}
			got := target.guards[before]
			if got.Trust != marketstate.ReleaseTrust || got.Target.ReleaseID != ref.ReleaseID || got.Target.ManifestSHA != v.ManifestSHA ||
				got.Next != "copies" || len(got.Streams) != 2 {
				t.Fatal("incorrect release-only transaction preconditions")
			}
		})
	}
}

func TestReleaseConfirmationKeepsPathAndRejectsRevocation(t *testing.T) {
	for _, scenario := range []string{"old", "expired", "caught-up"} {
		t.Run(scenario, func(t *testing.T) {
			l := newReleaseLab(t)
			s, ctx := l.p.catalog, t.Context()
			l.seed(t, func(i *planIndex) {
				if scenario == "expired" {
					i.ExpiresAt = testNow.Add(time.Minute)
				}
				if scenario == "old" {
					for n := range i.Plans {
						if i.Plans[n].PlanID == l.ref.PlanID {
							i.Plans[n].ReleaseID = "old"
						}
					}
				}
			})
			if scenario == "expired" {
				s.now = func() time.Time { return testNow.Add(2 * time.Minute) }
			}
			opts := releaseOptions{account: 1, confirmation: dto.CommunityResolutionRelease}
			result, err := s.resolveRelease(ctx, l.ref, opts)
			check(t, err)
			if result.indexed != nil || !slices.Equal(l.requests(), []string{keysPath, revPath, l.manifest}) {
				t.Fatal("direct confirmation used an index or display request")
			}
			if scenario != "caught-up" {
				_, err = s.resolveRelease(ctx, l.ref, releaseOptions{account: 1, confirmation: dto.CommunityResolutionCatalog})
				if !errors.Is(err, marketstate.ErrPreview) || len(l.requests()) != 3 {
					t.Fatal("catalog proof fell back to a direct read")
				}
			}
			d := checkedRelease{trust: result.trust, signed: result.detail.Signed}
			d.CommunityRelease = l.ref
			d.ResolutionSource = dto.CommunityResolutionRelease
			d.PublisherID, d.Source, d.ModelKey = result.detail.PublisherID, result.detail.Source, result.detail.ModelKey
			plan, err := result.trust.importPlan(s.now(), d)
			check(t, err)
			if (plan == nil) != (scenario == "old") {
				t.Fatal("incorrect optional index constraint")
			}
			_, _, err = result.trust.verifyDelivery(s.now(), plan, result.detail, fixture(t, "signed/"+l.v.Artifact), l.v.FileSHA)
			check(t, err)
			withdrawal := Revocation{PlanID: l.ref.PlanID, ReleaseID: l.ref.ReleaseID, Reason: "withdrawn", RevokedAt: s.now()}
			check(t, s.ImportRevocations(ctx, l.ref.Hub, l.a.revocations(t, 2, []Revocation{withdrawal})))
			latest, err := s.snapshot(ctx, l.ref.Hub)
			check(t, err)
			if _, err := latest.importPlan(s.now(), d); !errors.Is(err, ErrRevoked) {
				t.Fatal("revocation during staging not enforced")
			}
			if _, err := s.resolveRelease(ctx, l.ref, opts); !errors.Is(err, ErrRevoked) || len(l.requests()) != 3 {
				t.Fatal("revoked release reached the network")
			}
		})
	}
}
