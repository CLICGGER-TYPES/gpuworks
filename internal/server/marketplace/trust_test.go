package marketplace

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Independent test root can rotate or revoke test signers without retaining
// the real fixture root private key or requiring network access.
type authority struct {
	hub              Hub
	root, rev, index ed25519.PrivateKey
	keys             keyList
}

func newAuthority(t *testing.T) authority {
	h := testHub(t)
	list, err := h.decodeKeys(fixture(t, "keys.json"))
	check(t, err)
	root, key := keyPair(t)
	h.Roots = distribution.Keys{"root": root}
	a := authority{hub: h, root: key, keys: list}
	for i, k := range a.keys.Keys {
		if k.Purpose == indexPurpose || k.Purpose == revocationPurpose {
			pub, private := keyPair(t)
			a.keys.Keys[i].Public = b64.EncodeToString(pub)
			if k.Purpose == indexPurpose {
				a.index = private
			} else {
				a.rev = private
			}
		}
	}
	return a
}
func (a authority) service(t *testing.T, db *store.Store) *Service {
	t.Helper()
	s, err := New(db, []Hub{a.hub}, func() bool { return true }, nil)
	check(t, err)
	s.now = func() time.Time { return testNow }
	return s
}
func (a authority) certificate(t *testing.T, list keyList) []byte {
	return signForTest(t, keysPurpose, "root", a.root, list)
}
func (a authority) revocations(t *testing.T, revision int64, items []Revocation) []byte {
	return signForTest(t, revocationPurpose, "revocations-lab", a.rev, revocationList{head{"flitai", revision, testNow.Add(time.Hour)}, items})
}

func TestTrustRotationAndPermanentRevocations(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "revoked.db")
	a := newAuthority(t)
	v := vectors(t)[1]
	raw := fixture(t, "signed/"+v.Artifact)
	const hub = "flitai"
	t.Run("apply", func(t *testing.T) {
		db := testDB(t, dbPath)
		s := a.service(t, db)
		if _, err := s.VerifyOffline(ctx, hub, raw); !errors.Is(err, ErrUntrusted) {
			t.Fatal("no trusted list", err)
		}
		if err := s.ImportKeys(ctx, hub, fixture(t, "keys.json")); !errors.Is(err, ErrUntrusted) {
			t.Fatal("other root trusted", err)
		}
		list := a.keys
		list.Revision = 2
		check(t, s.ImportKeys(ctx, hub, a.certificate(t, list)))
		if !errors.Is(s.ImportKeys(ctx, hub, a.certificate(t, a.keys)), ErrRollback) {
			t.Fatal("lower key revision")
		}
		list.ExpiresAt = list.ExpiresAt.Add(time.Second)
		if !errors.Is(s.ImportKeys(ctx, hub, a.certificate(t, list)), ErrRollback) {
			t.Fatal("same revision fork")
		}
		list.Revision++
		list.HubID = "another"
		if s.ImportKeys(ctx, hub, a.certificate(t, list)) == nil {
			t.Fatal("wrong hub")
		}
		list.HubID = hub
		list.ExpiresAt = testNow
		if !errors.Is(s.ImportKeys(ctx, hub, a.certificate(t, list)), ErrExpired) {
			t.Fatal("expired material")
		}
		missing, err := s.VerifyOffline(ctx, hub, raw)
		check(t, err)
		if !missing.Verification.Stale || !missing.Verification.LastVerifiedAt.IsZero() {
			t.Fatal("missing revocation stream shown as fresh")
		}

		// Populate a previously installed version to test the local impact join.
		in := store.VerifiedCommunitySpec{HubID: hub, PlanID: v.Plan, ReleaseID: v.Release, PublisherID: missing.Manifest.PublisherID, PublisherKind: "individual",
			Version: missing.Manifest.Version, ReceivedFileSHA: v.FileSHA, ManifestSHA: v.ManifestSHA, PackageDigest: missing.PackageDigest, Manifest: missing.Envelope,
			Model: store.InferenceModel{ModelID: missing.Manifest.ModelKey, Specs: []store.InferenceSpecRow{{Name: missing.Manifest.SpecName,
				Image: "market:original", Engine: "vllm", Quantization: "bf16", WeightSources: "[]", GPUs: `{"vendor":"nvidia"}`}}}}
		_, _, err = db.StoreCommunitySpec(in)
		check(t, err)
		bad := in
		bad.PlanID = "P9"
		bad.ManifestSHA = "sha256:" + strings.Repeat("f", 64)
		if _, _, err = db.StoreCommunitySpec(bad); !errors.Is(err, store.ErrCommunityConflict) {
			t.Fatal("one release reused for another plan", err)
		}
		revoke := []Revocation{{v.Plan, v.Release, "withdrawn", testNow}}
		check(t, s.ImportRevocations(ctx, hub, a.revocations(t, 2, revoke)))
		for _, seq := range []int64{1, 2, 3} {
			if !errors.Is(s.ImportRevocations(ctx, hub, a.revocations(t, seq, []Revocation{})), ErrRollback) {
				t.Fatal("withdrawal erased", seq)
			}
		}
		if err := s.ImportRevocations(ctx, hub, a.revocations(t, 3, append(revoke, revoke...))); err == nil {
			t.Fatal("duplicate withdrawal")
		}
	})
	db := testDB(t, dbPath)
	s := a.service(t, db)
	s.enabled = func() bool { return false }
	s.now = func() time.Time { return testNow.Add(2 * time.Hour) }
	if _, err := s.VerifyOffline(ctx, hub, raw); !errors.Is(err, ErrRevoked) {
		t.Fatal("expired revocation forgotten", err)
	}
	impact, err := s.Impact(ctx, hub, db.InTenant(1), 2)
	check(t, err)
	if len(impact.Versions) != 1 || !impact.Versions[0].Current || impact.Versions[0].ReleaseID != v.Release || !impact.Verification.Stale || !impact.Verification.LastVerifiedAt.Equal(testNow) {
		t.Fatalf("lost impact: %+v", impact)
	}

	other := fixture(t, "signed/P1-R12.gpuworks-catalog.tar.gz")
	got, err := s.VerifyOffline(ctx, hub, other)
	if err != nil || !got.Verification.Stale {
		t.Fatal("missing stale warning", err)
	}
	for _, mode := range []string{"unknown", "expired", "future", "revoked"} {
		list := a.keys
		list.Keys = append([]onlineKey(nil), list.Keys...)
		list.Revision = a.keys.Revision + 2
		for i, k := range list.Keys {
			if k.Purpose != releasePurpose {
				continue
			}
			switch mode {
			case "unknown":
				list.Keys = append(list.Keys[:i], list.Keys[i+1:]...)
			case "expired":
				list.Keys[i].ExpiresAt = testNow
			case "future":
				list.Keys[i].NotBefore = testNow.Add(5 * time.Hour)
			case "revoked":
				list.Keys[i].Status = "revoked"
			}
			break
		}
		check(t, s.ImportKeys(ctx, hub, a.certificate(t, list)))
		if _, err = s.VerifyOffline(ctx, hub, other); !errors.Is(err, ErrUntrusted) {
			t.Fatalf("%s signer: %v", mode, err)
		}
		a.keys.Revision = list.Revision
	}
	a.keys.Revision++
	if !errors.Is(s.ImportKeys(ctx, hub, a.certificate(t, a.keys)), ErrRollback) {
		t.Fatal("reactivated revoked key")
	}
}

func TestRetiredRevocationSignerAndExpiringRelease(t *testing.T) {
	ctx := t.Context()
	a := newAuthority(t)
	s := a.service(t, testDB(t, ":memory:"))
	const hub = "flitai"
	v := vectors(t)[0]
	data := fixture(t, "signed/"+v.Artifact)
	check(t, s.ImportKeys(ctx, hub, a.certificate(t, a.keys)))
	check(t, s.ImportRevocations(ctx, hub, a.revocations(t, 1, []Revocation{})))
	a.keys.Revision++
	for i, k := range a.keys.Keys {
		switch k.Purpose {
		case revocationPurpose:
			a.keys.Keys[i].Status = "revoked"
		case releasePurpose:
			a.keys.Keys[i].ExpiresAt = testNow.Add(time.Minute)
		}
	}
	check(t, s.ImportKeys(ctx, hub, a.certificate(t, a.keys)))
	got, err := s.VerifyOffline(ctx, hub, data)
	check(t, err)
	if !got.Verification.Stale || !got.Verification.LastVerifiedAt.Equal(testNow) {
		t.Fatal("retired signer still marked current")
	}
	if err = s.ImportRevocations(ctx, hub, a.revocations(t, 2, []Revocation{})); !errors.Is(err, ErrUntrusted) {
		t.Fatal("retired signer refreshed revocations", err)
	}
	x, err := s.snapshot(ctx, hub)
	check(t, err)
	s.now = func() time.Time { return testNow.Add(time.Minute) }
	if _, err = s.remember(ctx, x, got); !errors.Is(err, ErrUntrusted) {
		t.Fatal("release expired during verification", err)
	}
}

func TestReleasePinsSurviveIndexRemoval(t *testing.T) {
	ctx := t.Context()
	a := newAuthority(t)
	s := a.service(t, testDB(t, ":memory:"))
	check(t, s.ImportKeys(ctx, "flitai", a.certificate(t, a.keys)))
	check(t, s.ImportRevocations(ctx, "flitai", a.revocations(t, 1, []Revocation{})))
	var env envelope
	check(t, json.Unmarshal(fixture(t, "index.json"), &env))
	raw, err := decode64(env.Payload)
	check(t, err)
	var index planIndex
	check(t, strictJSON(raw, &index))
	accept := func(idx planIndex) error {
		return s.accept(ctx, "flitai", "index", signForTest(t, indexPurpose, "index-lab", a.index, idx))
	}
	check(t, accept(index))
	deleted := index
	deleted.Revision++
	deleted.Plans = []Plan{}
	check(t, accept(deleted))
	if !errors.Is(accept(index), ErrRollback) {
		t.Fatal("stale index")
	}
	index.Revision += 2
	index.Plans[0].ManifestSHA = digest([]byte("substitution"))
	if !errors.Is(accept(index), store.ErrCommunityConflict) {
		t.Fatal("release silently rebound")
	}
	got, err := s.Browse(ctx, "flitai", "", nil)
	if err != nil || len(got.Plans) != 0 || got.Verification.IndexRevision != 2 {
		t.Fatal("failed index changed catalog", err)
	}
}

func TestPurposeAndStrictEncoding(t *testing.T) {
	pub, priv := keyPair(t)
	keys := distribution.Keys{"test": pub}
	raw := signForTest(t, releasePurpose, "test", priv, struct {
		ID string `json:"id"`
	}{"sample"})
	for _, purpose := range []string{keysPurpose, revocationPurpose, indexPurpose, detailPurpose} {
		if _, _, err := open(raw, purpose, keys); !errors.Is(err, ErrUntrusted) {
			t.Fatal("cross-purpose verification", purpose)
		}
	}
	for _, bad := range [][]byte{
		bytes.Replace(raw, []byte(`{"`), []byte(`{"key_id":"test","`), 1),
		bytes.Replace(raw, []byte(`{"`), []byte(`{"key_\u0069d":"test","`), 1),
		bytes.Replace(raw, []byte("key_id"), []byte("KEY_ID"), 1),
		bytes.Replace(raw, []byte(`"signature"`), []byte(`"extra":0,"signature"`), 1),
		bytes.Replace(raw, []byte(`"payload":"`), []byte(`"payload":"=`), 1),
		append(bytes.Clone(raw), '0'),
		{0xff},
	} {
		if _, _, err := open(bad, releasePurpose, keys); err == nil {
			t.Fatal("accepted malformed envelope")
		}
	}
}
