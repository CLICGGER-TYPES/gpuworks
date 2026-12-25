package marketplace

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var testNow = time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	check(t, err)
	return raw
}

func testHub(t *testing.T) Hub {
	t.Helper()
	var roots struct {
		TestOnly       bool `json:"test_only"`
		Root, Official struct {
			ID     string `json:"key_id"`
			Public string `json:"public_key"`
		}
	}
	check(t, json.Unmarshal(fixture(t, "trust.json"), &roots))
	if !roots.TestOnly {
		t.Fatal("expected test-only roots")
	}
	root, err := decode64(roots.Root.Public)
	check(t, err)
	pub, err := decode64(roots.Official.Public)
	check(t, err)
	return Hub{ID: "flitai", Roots: distribution.Keys{roots.Root.ID: root}, Official: distribution.Keys{roots.Official.ID: pub}}
}

func testDB(t *testing.T, path string) *store.Store {
	t.Helper()
	db, err := store.Open(path, bus.New())
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	return db
}

func testService(t *testing.T, db *store.Store) *Service {
	t.Helper()
	s, err := New(db, []Hub{testHub(t)}, func() bool { return true }, nil)
	check(t, err)
	s.now = func() time.Time { return testNow }
	return s
}

func loadCatalog(t *testing.T, s *Service) {
	t.Helper()
	for _, stream := range []string{"keys", "revocations", "index"} {
		if err := s.accept(t.Context(), "flitai", stream, fixture(t, stream+".json")); err != nil {
			t.Fatalf("import %s: %v", stream, err)
		}
	}
}

func TestCommunityCatalogPolicyControlsVisibilityAndReads(t *testing.T) {
	db := testDB(t, filepath.Join(t.TempDir(), "catalog.db"))
	catalog := testService(t, db)
	loadCatalog(t, catalog)
	enabled := false
	catalog.enabled = func() bool { return enabled }
	previews := NewPreviews(catalog, db, nil)
	for _, allow := range []bool{false, true, false} {
		enabled = allow
		if previews.OnlineEnabled() != allow {
			t.Fatal("visibility did not follow the configured policy")
		}
		plans, err := previews.ListPlans(t.Context(), "", "")
		if !allow {
			if err == nil || len(plans.Items) != 0 {
				t.Fatal("offline policy exposed the cached catalog")
			}
			continue
		}
		check(t, err)
		if len(plans.Items) == 0 || plans.LastVerifiedAt == nil {
			t.Fatal("missing verified index")
		}
	}
}

type vector struct {
	Name, Artifact, Detail string
	Plan                   string `json:"plan_id"`
	Release                string `json:"release_id"`
	ManifestSHA            string `json:"manifest_sha"`
	FileSHA                string `json:"file_sha"`
}

func vectors(t *testing.T) []vector {
	var set struct{ Vectors []vector }
	check(t, json.Unmarshal(fixture(t, "signed/vectors.json"), &set))
	if len(set.Vectors) != 4 {
		t.Fatal("expected four signed releases")
	}
	return set.Vectors
}

func TestSignedDeliveries(t *testing.T) {
	ctx := t.Context()
	s := testService(t, testDB(t, ":memory:"))
	loadCatalog(t, s)
	for _, v := range vectors(t) {
		t.Run(v.Name, func(t *testing.T) {
			data := fixture(t, "signed/"+v.Artifact)
			signed := fixture(t, "signed/"+v.Detail)
			offline, err := s.VerifyOffline(ctx, "", data)
			if err != nil {
				t.Fatalf("offline: %v", err)
			}
			online, err := s.VerifyOnline(ctx, "flitai", v.Plan, v.Release, signed, data)
			if err != nil {
				t.Fatalf("online: %v", err)
			}
			if !reflect.DeepEqual(online, offline) || online.ReceivedFileSHA != v.FileSHA || online.ManifestSHA != v.ManifestSHA ||
				online.Manifest.ReleaseID != v.Release || online.Manifest.PlanID != v.Plan || online.Verification.Stale ||
				(online.OfficialProof != nil) != (online.Manifest.Source == "official") || len(online.Catalog.Models) != 1 {
				t.Fatal("lost release binding")
			}
			if v.Name == "P2-R20" && (len(online.Risks) != 3 || online.Catalog.Models[0].Specs[0].PreStartScript == "") {
				t.Fatal("lost high-risk fields")
			}
			if online.Format == "tar.gz" {
				if online.PackageDigest == "" {
					t.Fatal("missing native digest")
				}
				wrapped := bytes.Clone(data)
				wrapped[4] ^= 1
				other, err := s.VerifyOffline(ctx, "flitai", wrapped)
				check(t, err)
				if other.ReceivedFileSHA == v.FileSHA || other.ManifestSHA != v.ManifestSHA || other.PackageDigest != online.PackageDigest {
					t.Fatal("changed content on repack")
				}
				if _, err = s.VerifyOnline(ctx, "flitai", v.Plan, v.Release, signed, wrapped); !errors.Is(err, ErrMismatch) {
					t.Fatal("online repack", err)
				}
			}
			if _, err = s.VerifyOffline(ctx, "missing", data); !errors.Is(err, ErrHub) {
				t.Fatal("unknown hub", err)
			}
			if _, err = s.VerifyOnline(ctx, "flitai", v.Plan, v.Release+"a", signed, data); !errors.Is(err, ErrMismatch) {
				t.Fatal("wrong version", err)
			}
			if _, err = s.VerifyOnline(ctx, "flitai", v.Plan, v.Release, fixture(t, "index.json"), data); err == nil {
				t.Fatal("accepted another purpose as detail")
			}
		})
	}
	if _, err := s.VerifyOffline(ctx, "flitai", fixture(t, "signed/P1-tampered.gpuworks-catalog.tar.gz")); !errors.Is(err, ErrMismatch) {
		t.Fatal("signed attachment mutation", err)
	}
	rows, err := s.db.CommunityInstalled(ctx, "flitai")
	if err != nil || len(rows) != 0 {
		t.Fatal("verification installed a catalog")
	}
	h20 := chipmatch.ReportedGPU("NVIDIA H20", "nvidia", "", "9.0")
	found, err := s.Browse(ctx, "flitai", "H20-BF16", &h20)
	check(t, err)
	if len(found.Plans) != 2 || found.Plans[0].PublisherID == found.Plans[1].PublisherID || found.Plans[0].ModelKey != found.Plans[1].ModelKey || found.Plans[0].SpecName != found.Plans[1].SpecName {
		t.Fatal("same-name versions collapsed")
	}
	h20.Name = "NVIDIA H200"
	found, err = s.Browse(ctx, "flitai", "h20-bf16", &h20)
	if err != nil || len(found.Plans) != 0 {
		t.Fatal("wrong model matched", err)
	}
}

func signForTest(t *testing.T, purpose, id string, key ed25519.PrivateKey, data any) []byte {
	t.Helper()
	payload, err := json.Marshal(data)
	check(t, err)
	var buf bytes.Buffer
	for _, v := range [][]byte{[]byte(purpose), []byte(id), payload} {
		check(t, binary.Write(&buf, binary.BigEndian, uint32(len(v))))
		buf.Write(v)
	}
	raw, err := json.Marshal(envelope{KeyID: id, Payload: b64.EncodeToString(payload), Signature: b64.EncodeToString(ed25519.Sign(key, buf.Bytes()))})
	check(t, err)
	return raw
}

func keyPair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	check(t, err)
	return pub, priv
}

func TestSignedDetailMustMatchActualRelease(t *testing.T) {
	ctx := t.Context()
	a := newAuthority(t)
	a.keys = trustedFixtures(t).keys
	pub, priv := keyPair(t)
	for i, key := range a.keys.Keys {
		if key.Purpose == detailPurpose {
			a.keys.Keys[i].Public = b64.EncodeToString(pub)
		}
	}
	s := a.service(t, testDB(t, ":memory:"))
	const hub = "flitai"
	check(t, s.ImportKeys(ctx, hub, a.certificate(t, a.keys)))
	check(t, s.ImportRevocations(ctx, hub, fixture(t, "revocations.json")))
	check(t, s.accept(ctx, hub, "index", fixture(t, "index.json")))
	v := vectors(t)[1]
	data := fixture(t, "signed/"+v.Artifact)
	var env envelope
	check(t, strictJSON(fixture(t, "signed/"+v.Detail), &env))
	payload, err := decode64(env.Payload)
	check(t, err)
	verify := func(d Detail) error {
		raw := signForTest(t, detailPurpose, env.KeyID, priv, d)
		_, err := s.VerifyOnline(ctx, hub, v.Plan, v.Release, raw, data)
		return err
	}
	var original Detail
	check(t, strictJSON(payload, &original))
	check(t, verify(original))
	for name, change := range map[string]func(*Detail){
		"risk value": func(d *Detail) { d.Risks[0].Value += "changed" },
		"risk level": func(d *Detail) { d.Risks[0].Level = "low" },
		"script":     func(d *Detail) { d.PreStartScript = "" },
		"image":      func(d *Detail) { d.Image += "-other" },
		"arguments":  func(d *Detail) { d.Args = append(d.Args, "--different") },
		"publisher":  func(d *Detail) { d.PublisherID = "another" },
		"file":       func(d *Detail) { d.FileSHA = digest(nil) },
	} {
		var d Detail
		check(t, strictJSON(payload, &d))
		change(&d)
		if err := verify(d); !errors.Is(err, ErrMismatch) {
			t.Errorf("accepted inconsistent %s or rejected for wrong reason: %v", name, err)
		}
	}
}

func TestStreamDurability(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	t.Run("seed", func(t *testing.T) { loadCatalog(t, testService(t, testDB(t, path))) })
	s := testService(t, testDB(t, path))
	all, err := s.Browse(ctx, "flitai", "", nil)
	check(t, err)
	if len(all.Plans) != 4 || !all.LastVerifiedAt.Equal(testNow) || all.Verification.IndexRevision != 1 {
		t.Fatal("index lost after restart")
	}
	s.now = func() time.Time { return testNow.Add(32 * 24 * time.Hour) }
	if _, err = s.Browse(ctx, "flitai", "", nil); !errors.Is(err, ErrExpired) {
		t.Fatal("expired index reused", err)
	}
	if _, err = s.VerifyOffline(ctx, "", fixture(t, "signed/P2-R20.yaml")); !errors.Is(err, ErrExpired) {
		t.Fatal("expired key list accepted", err)
	}
}
