package app

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Model a publisher replacing its 8K archive with a 32K YAML release.
// Keep the real file manifest and risk projection. Only test identities,
// version and approval signatures are issued in this fixture.
func issueUpgrade(t *testing.T, r *importRig) []byte {
	return signedUpgrade(t, r, "P1")
}

func signedUpgrade(t *testing.T, r *importRig, plan string) []byte {
	t.Helper()
	encoding := base64.RawURLEncoding
	encode := func(v any) []byte { b, err := json.Marshal(v); requireImport(t, err); return b }
	decode := func(text string) []byte { b, err := encoding.DecodeString(text); requireImport(t, err); return b }
	payload := func(raw []byte) []byte {
		var env map[string]string
		requireImport(t, json.Unmarshal(raw, &env))
		return decode(env["payload"])
	}
	sign := func(purpose, id string, key ed25519.PrivateKey, body []byte) []byte {
		var input []byte
		for _, part := range [][]byte{[]byte(purpose), []byte(id), body} {
			input = binary.BigEndian.AppendUint32(input, uint32(len(part)))
			input = append(input, part...)
		}
		return encode(map[string]string{"key_id": id, "payload": encoding.EncodeToString(body), "signature": encoding.EncodeToString(ed25519.Sign(key, input))})
	}
	root, p1, err := ed25519.GenerateKey(nil)
	requireImport(t, err)
	release, p2, err := ed25519.GenerateKey(nil)
	requireImport(t, err)
	var trust map[string]json.RawMessage
	trustPath := filepath.Join(r.trust, "trust.json")
	raw, err := os.ReadFile(trustPath)
	requireImport(t, err)
	requireImport(t, json.Unmarshal(raw, &trust))
	trust["root"] = encode(map[string]string{"key_id": "upgrade-root", "public_key": encoding.EncodeToString(root)})
	requireImport(t, os.WriteFile(trustPath, encode(trust), 0600))
	var list map[string]json.RawMessage
	requireImport(t, json.Unmarshal(payload(importFixture(t, "keys.json")), &list))
	var keys []map[string]string
	requireImport(t, json.Unmarshal(list["keys"], &keys))
	for _, k := range keys {
		if k["purpose"] == "flitai-release-v1" {
			keys = append(keys, map[string]string{"key_id": "upgrade-release", "purpose": k["purpose"], "not_before": k["not_before"], "expires_at": k["expires_at"], "status": "active", "public_key": encoding.EncodeToString(release)})
			break
		}
	}
	list["keys"] = encode(keys)
	requireImport(t, os.WriteFile(filepath.Join(r.trust, "keys.json"), sign("flitai-keys-v1", "upgrade-root", p1, encode(list)), 0600))
	line, body, found := bytes.Cut(importFixture(t, "signed/P2-R20.yaml"), []byte("\n"))
	if !found {
		t.Fatal("missing signed header")
	}
	const prefix = "# flitai-release-v1 "
	var manifest officialspec.Manifest
	requireImport(t, json.Unmarshal(payload(decode(string(line[len(prefix):]))), &manifest))
	if plan == "P1" {
		manifest.PlanID = "P1"
		manifest.PublisherID = "fixture-lin-lab"
		manifest.Version = "v1.1"
	} else if plan == "P2" {
		manifest.Version = "v2.1"
	} else {
		t.Fatal("unexpected plan")
	}
	manifest.ReleaseID = "rel-upgrade"
	env := sign("flitai-release-v1", "upgrade-release", p2, encode(manifest))
	return append([]byte(prefix+encoding.EncodeToString(env)+"\n"), body...)
}

func TestCommunityImportExplicitUpgrade(t *testing.T) {
	r := unstartedImportRig(t)
	next := issueUpgrade(t, r)
	r.start(t)
	raw := importFixture(t, "signed/P1-R12.gpuworks-catalog.tar.gz")
	initial, _ := r.preview(t, raw)
	old := importResponse(t, r.send(r.request(t, raw, confirmData(t, initial, "import_only"), "original", "")))
	prior, err := r.db.CommunityArtifact(t.Context(), initial.Hub, initial.PlanID, old.ReleaseID)
	requireImport(t, err)
	if prior == nil {
		t.Fatal("missing original release")
	}
	before, err := r.files.ReadAsset(prior.PackageDigest, initial.ModelKey, "assets/sampling.json")
	requireImport(t, err)
	// An existing catalog can know more about the publisher than the
	// offline envelope. The upgrade must keep its original classification.
	requireImport(t, r.db.DB().Model(&store.CommunityCopy{}).Where("copy_id = ?", old.CopyID).Update("publisher_kind", "organization").Error)
	// Freeze an old reference just as a deployment origin would.
	ref := store.DeploymentOrigin{TenantID: 1, DeploymentID: 88, OwnerAccountID: 1, CopyID: old.CopyID, LocalReleaseID: prior.ID, EffectiveConfigSHA: "old", EffectiveParams: []byte(`{"context_length":8192}`), ArtifactRefs: []byte(`["` + prior.PackageDigest + `"]`)}
	requireImport(t, r.db.DB().Create(&ref).Error)
	p, tag := r.preview(t, next)
	if tag != `"1"` || p.ExpectedLocalReleaseID == nil || *p.ExpectedLocalReleaseID != old.ReleaseID ||
		!slices.Contains(p.Diff, dto.CommunityDifference{Field: "context_length", From: "8192", To: "32768"}) {
		t.Fatal("upgrade lacks version or context diff")
	}
	competing, _ := r.preview(t, next)
	meta := confirmData(t, p, "import_only")
	withoutOld := p
	withoutOld.ExpectedLocalReleaseID = nil
	expectImport(t, r.send(r.request(t, next, confirmData(t, withoutOld, "import_only"), "upgrade", tag)), 412, messages.ErrorCommunityRevision)
	expectImport(t, r.send(r.request(t, next, meta, "upgrade", "")), 412, messages.ErrorCommunityRevision)
	db, err := r.db.DB().DB()
	requireImport(t, err)
	_, err = db.Exec(`CREATE TRIGGER reject_upgrade BEFORE INSERT ON community_operations BEGIN SELECT RAISE(ABORT,'upgrade failure fixture'); END`)
	requireImport(t, err)
	expectImport(t, r.send(r.request(t, next, meta, "upgrade", tag)), 500, messages.ErrorCommunityUnavailable)
	_, err = db.Exec("DROP TRIGGER reject_upgrade")
	requireImport(t, err)
	r.counts(t, 1, 1, 1)
	current, err := r.db.CommunityCopies(t.Context())
	requireImport(t, err)
	if len(current) != 1 || current[0].ReleaseID != old.ReleaseID || current[0].Revision != 1 {
		t.Fatal("failed upgrade moved the pointer")
	}
	if _, err = r.files.ReadReceived(p.FileSHA, dto.CommunityMaxArtifactBytes); !os.IsNotExist(err) {
		t.Fatal("failed upgrade left a new file")
	}
	out := importResponse(t, r.send(r.request(t, next, meta, "upgrade", tag)))
	if out.Reused || out.CopyID != old.CopyID || out.ReleaseID != p.ReleaseID {
		t.Fatal("wrong upgraded copy")
	}
	expectImport(t, r.send(r.request(t, next, confirmData(t, competing, "import_only"), "competing", tag)), 412, messages.ErrorCommunityRevision)
	if retry := importResponse(t, r.send(r.request(t, next, meta, "upgrade", tag))); retry != out {
		t.Fatal("lost upgrade retry")
	}
	current, err = r.db.CommunityCopies(t.Context())
	requireImport(t, err)
	if len(current) != 1 || current[0].Revision != 2 || current[0].ReleaseID != p.ReleaseID || current[0].PublisherKind != "organization" {
		t.Fatal("unexpected revision or publisher")
	}
	r.counts(t, 1, 2, 2)
	r.files.PruneUnreferenced(t.Context(), r.db, slog.Default())
	origin, err := r.db.InTenant(1).DeploymentOrigin(1, 88)
	requireImport(t, err)
	after, err := r.files.ReadAsset(prior.PackageDigest, initial.ModelKey, "assets/sampling.json")
	requireImport(t, err)
	original, err := r.files.ReadReceived(prior.ReceivedFileSHA, dto.CommunityMaxArtifactBytes)
	requireImport(t, err)
	if origin.LocalReleaseID != prior.ID || !bytes.Equal(before, after) || !bytes.Equal(raw, original) {
		t.Fatal("upgrade changed prior files or references")
	}
	t.Log("upgrade changed 8192 to 32768, version advanced once, old reference retained the 44-byte asset")
}
