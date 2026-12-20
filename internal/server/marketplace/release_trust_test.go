package marketplace

import (
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

func TestDirectReleaseRefusesUnsafeLocators(t *testing.T) {
	ctx, l := t.Context(), newReleaseLab(t)
	s := l.p.catalog
	for _, bad := range []struct {
		hub, plan, release string
		want               error
	}{
		{"https://elsewhere.invalid", l.v.Plan, l.v.Release, ErrHub},
		{"flitai", "P/2", l.v.Release, ErrMismatch},
		{"flitai", l.v.Plan, "../other", ErrMismatch},
		{"flitai", l.v.Plan, "R20?token=x", ErrMismatch},
	} {
		if _, err := s.FetchDetail(ctx, bad.hub, bad.plan, bad.release); !errors.Is(err, bad.want) {
			t.Fatal(err)
		}
	}
	l.seed(t, func(i *planIndex) { i.ExpiresAt = testNow.Add(time.Minute) })
	s.now = func() time.Time { return testNow.Add(2 * time.Minute) }
	if _, err := s.FetchDetail(ctx, l.ref.Hub, "P1", l.ref.ReleaseID); !errors.Is(err, errReplaced) {
		t.Fatal("wrong plan", err)
	}
	s.enabled = func() bool { return false }
	if _, err := l.fetch(ctx); !errors.Is(err, ErrOffline) {
		t.Fatal("disabled", err)
	}
	if len(l.requests()) != 0 {
		t.Fatal("invalid locator reached network")
	}
}

func TestDirectReleaseRefusesBadTrust(t *testing.T) {
	ctx, l := t.Context(), newReleaseLab(t)
	s := l.p.catalog
	a := l.a
	current := a.keys
	current.Revision++
	check(t, s.ImportKeys(ctx, "flitai", a.certificate(t, current)))
	other := Revocation{PlanID: "other", ReleaseID: "withdrawn", Reason: "retired", RevokedAt: testNow}
	check(t, s.ImportRevocations(ctx, "flitai", a.revocations(t, 2, []Revocation{other})))
	for _, tc := range []struct {
		name, path string
		body       []byte
		want       error
	}{
		{"key rollback", keysPath, a.certificate(t, a.keys), ErrRollback},
		{"another root", keysPath, fixture(t, "keys.json"), ErrUntrusted},
		{"withdrawal rollback", revPath, a.revocations(t, 1, []Revocation{other}), ErrRollback},
		{"dropped tombstone", revPath, a.revocations(t, 3, []Revocation{}), ErrRollback},
		{"withdrawal signer", revPath, fixture(t, "revocations.json"), ErrUntrusted},
		{"wrong 304 tag", revPath, nil, ErrMismatch},
		{"missing 304 tag", keysPath, nil, ErrMismatch},
		{"wrong release", l.manifest, fixture(t, "signed/"+vectors(t)[0].Detail), ErrMismatch},
		{"wrong signing purpose", l.manifest, a.certificate(t, current), ErrUntrusted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l.hook.Store(func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == tc.path {
					if tc.body == nil {
						if tc.path == revPath {
							w.Header().Set("ETag", "\"different\"")
						}
						w.WriteHeader(304)
					} else {
						_, _ = w.Write(tc.body)
					}
				} else if r.URL.Path == keysPath || r.URL.Path == revPath {
					w.Header().Set("ETag", r.Header.Get("If-None-Match"))
					w.WriteHeader(304)
				} else {
					return false
				}
				return true
			})
			before := len(l.requests())
			_, err := l.fetch(ctx)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			want := []string{keysPath, revPath, l.manifest}
			if got := l.requests()[before:]; !slices.Equal(got, want[:slices.Index(want, tc.path)+1]) {
				t.Fatalf("did not stop at invalid stream: %v", got)
			}
		})
	}
}

func TestDirectReleaseRejectsConflictingIndexEvenAfterExpiry(t *testing.T) {
	for _, badSignature := range []bool{false, true} {
		ctx, l := t.Context(), newReleaseLab(t)
		s := l.p.catalog
		l.seed(t, func(i *planIndex) {
			i.ExpiresAt = testNow.Add(time.Minute)
			for j := range i.Plans {
				if i.Plans[j].ReleaseID == l.v.Release {
					i.Plans[j].FileSHA = digest([]byte("different file"))
				}
			}
		})
		if badSignature {
			x, err := s.snapshot(ctx, "flitai")
			check(t, err)
			damaged := x.row("index")
			damaged.Revision++
			damaged.SignedBytes = fixture(t, "index.json") // Different signing authority, intact digest.
			damaged.Digest = digest(damaged.SignedBytes)
			check(t, s.db.AcceptCommunityMaterial(ctx, "flitai", x.rows, &damaged, nil))
		}
		s.now = func() time.Time { return testNow.Add(2 * time.Minute) }
		_, err := l.fetch(ctx)
		if badSignature {
			if !errors.Is(err, ErrUntrusted) || len(l.requests()) != 0 {
				t.Fatal("invalid index became a miss", err, l.requests())
			}
		} else if !errors.Is(err, ErrMismatch) {
			t.Fatal("same release changed file", err)
		}
	}
}

func TestDirectReleaseRechecksWithdrawal(t *testing.T) {
	for _, during := range []bool{false, true} {
		ctx, l := t.Context(), newReleaseLab(t)
		s := l.p.catalog
		withdrawn := l.a.revocations(t, 2, []Revocation{{PlanID: l.v.Plan, ReleaseID: l.v.Release, Reason: "retired", RevokedAt: testNow}})
		l.hook.Store(func(w http.ResponseWriter, r *http.Request) bool {
			if !during && r.URL.Path == revPath {
				_, _ = w.Write(withdrawn)
				return true
			}
			if during && r.URL.Path == l.manifest {
				if err := s.ImportRevocations(ctx, "flitai", withdrawn); err != nil {
					t.Error(err)
				}
			}
			return false
		})
		for range 2 {
			if _, err := l.fetch(ctx); !errors.Is(err, ErrRevoked) {
				t.Fatal("revocation not honored", err)
			}
		}
		want := []string{keysPath, revPath}
		if during {
			want = append(want, l.manifest)
		}
		if !slices.Equal(l.requests(), want) {
			t.Fatal("known revocation reached network", l.requests())
		}
	}
}

func TestDirectReleaseRechecksRotationAndExpiry(t *testing.T) {
	ctx, l := t.Context(), newReleaseLab(t)
	s := l.p.catalog
	_, err := l.fetch(ctx)
	check(t, err)
	s.now = func() time.Time { return testNow.Add(time.Hour) }
	if _, err = l.fetch(ctx); !errors.Is(err, ErrExpired) {
		t.Fatal("304 extended signed expiry", err)
	}
	s.now = func() time.Time { return testNow.Add(time.Minute) }
	rotated := l.a.keys
	rotated.Revision++
	doc := l.a.certificate(t, rotated)
	l.hook.Store(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == l.manifest {
			if err := s.ImportKeys(ctx, "flitai", doc); err != nil {
				t.Error(err)
			}
		}
		return false
	})
	if _, err = l.fetch(ctx); !errors.Is(err, marketstate.ErrConflict) {
		t.Fatal("accepted concurrent rotation", err)
	}
}

func TestSignedReleaseWithoutCatalogRow(t *testing.T) {
	x := trustedFixtures(t)
	v := vectors(t)[1]
	d, err := x.signedDetail(testNow, v.Plan, v.Release, fixture(t, "signed/"+v.Detail))
	check(t, err)
	pub, key := keyPair(t)
	x.keys.Keys = append(x.keys.Keys, onlineKey{ID: "tester", Public: b64.EncodeToString(pub), Purpose: detailPurpose, Status: "active", NotBefore: testNow.Add(-time.Hour), ExpiresAt: testNow.Add(time.Hour)})
	for name, change := range map[string]func(*Detail){
		"hub":        func(d *Detail) { d.HubID = "other" },
		"plan":       func(d *Detail) { d.PlanID = "wrong" },
		"file":       func(d *Detail) { d.FileSHA = "wrong" },
		"oversize":   func(d *Detail) { d.Size = MaxArtifactBytes + 1 },
		"extension":  func(d *Detail) { d.Format = "zip" },
		"capability": func(d *Detail) { d.Capabilities = []string{"unavailable"} },
		"config":     func(d *Detail) { d.ConfigSHA = digest([]byte("new")) },
		"manifest":   func(d *Detail) { d.ManifestSHA = digest([]byte("unbound")) },
		"publisher":  func(d *Detail) { d.PublisherID = "pub-official" },
		"model":      func(d *Detail) { d.ModelKey = "elsewhere" },
		"spec":       func(d *Detail) { d.SpecName = "wrong" },
		"risk":       func(d *Detail) { d.Risks[0].Value = "different" },
		"file path":  func(d *Detail) { d.Files[0].Path = "../outside" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := d
			bad.Files = slices.Clone(d.Files)
			bad.Risks = slices.Clone(d.Risks)
			change(&bad)
			raw := signForTest(t, detailPurpose, "tester", key, bad)
			if _, err := x.signedDetail(testNow, v.Plan, v.Release, raw); !errors.Is(err, ErrMismatch) {
				t.Fatal("accepted conflicting claim", err)
			}
		})
	}
}
