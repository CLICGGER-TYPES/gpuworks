package marketplace

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

func TestOfflinePreviewNoWrites(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "preview.db")
	db := testDB(t, path)
	s := testService(t, db)
	check(t, s.ImportKeys(ctx, "flitai", fixture(t, "keys.json")))
	check(t, s.ImportRevocations(ctx, "flitai", fixture(t, "revocations.json")))
	s.enabled = func() bool { t.Fatal("offline preview consulted network policy"); return true }
	p := NewPreviews(s, db, deployment.CommunityInventory{Store: db})
	reader, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	check(t, err)
	defer reader.Close()
	counts := func() map[string]int {
		result := map[string]int{}
		for _, table := range []string{"inference_models", "inference_specs", "models", "model_files", "image_versions", "community_copies", "community_releases", "community_release_digests", "community_operations", "deployments", "instances"} {
			var n int
			check(t, reader.QueryRow("SELECT count(*) FROM "+table).Scan(&n))
			result[table] = n
		}
		return result
	}
	before := counts()
	for _, v := range vectors(t) {
		data := fixture(t, "signed/"+v.Artifact)
		result, err := p.Offline(ctx, Viewer{Account: 7, Tenant: 1}, data)
		check(t, err)
		m := result.Manifest
		if m.PlanID != v.Plan || m.ReleaseID != v.Release || result.FileSHA != v.FileSHA || result.ManifestSHA != v.ManifestSHA ||
			result.ExpectedRelease != nil || result.Revision != 0 || len(result.Diff) != 0 || result.Token == "" ||
			result.Verification.Stale || !result.Verification.LastVerifiedAt.Equal(testNow) || !result.ExpiresAt.Equal(testNow.Add(5*time.Minute)) {
			t.Fatalf("wrong preview identity or status for %s", v.Name)
		}
		want := []string{messages.ErrorCommunityHardware, messages.ErrorCommunityImage, messages.ErrorCommunityWeights, messages.ErrorCommunityDeploy}
		if !slices.Equal(result.Blockers, want) {
			t.Fatalf("%s blockers %v", v.Name, result.Blockers)
		}
		switch v.Name {
		case "P1-R12":
			if result.Format != "tar.gz" || len(m.Files) != 3 || m.Files[1].Path != "models/qwen/qwen3-8b/assets/sampling.json" || m.Files[1].Size != 44 || len(result.Risks) != 1 || result.Risks[0].Code != "bundled_files" {
				t.Fatal("missing signed attachment")
			}
		case "P2-R20":
			if len(result.Risks) != 3 || result.Risks[1].Field != "spec.pre_start_script" || result.Risks[1].Value != "#!/bin/sh\necho 'H20 preflight fixture'\n" {
				t.Fatal("risk not projected from signed spec")
			}
		default:
			if m.Source != "official" {
				t.Fatal("lost official status")
			}
		}
		t.Logf("%s %s received=%s files=%d risks=%d blockers=%v", v.Name, m.ReleaseID, result.FileSHA, len(m.Files), len(result.Risks), result.Blockers)
	}
	cancelled, stop := context.WithCancel(ctx)
	stop()
	if _, err = p.Offline(cancelled, Viewer{Account: 7, Tenant: 1}, fixture(t, "signed/P2-R20.yaml")); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	after := counts()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("preview changed local state: %v -> %v", before, after)
	}
	t.Logf("before and after cancellation: %v", after)
}

func (p *Previews) valid(token string, b ticketBinding) bool {
	_, err := p.ticketDeadline(token, b)
	return err == nil
}

func TestPreviewTicketBindingAndExpiry(t *testing.T) {
	db := testDB(t, ":memory:")
	s := testService(t, db)
	check(t, s.ImportKeys(t.Context(), "flitai", fixture(t, "keys.json")))
	p := NewPreviews(s, db, deployment.CommunityInventory{Store: db})
	who := Viewer{Account: 3, Tenant: 1, CanDeploy: true}
	raw := fixture(t, "signed/P2-R20.yaml")
	result, err := p.Offline(t.Context(), who, raw)
	check(t, err)
	_, v, err := s.inspectOffline(t.Context(), "", raw)
	check(t, err)
	b := bindOffline(who, v, nil, result.Verification)
	if !p.valid(result.Token, b) || !result.Verification.Stale || !result.Verification.LastVerifiedAt.IsZero() {
		t.Fatal("ticket missing or unknown revocation status was presented as fresh")
	}
	next, err := p.Offline(t.Context(), who, raw)
	check(t, err)
	if next.Token == result.Token || p.valid(next.Token+"!", b) || NewPreviews(s, db, deployment.CommunityInventory{Store: db}).valid(next.Token, b) {
		t.Fatal("ticket reused, malformed, or accepted after restart")
	}
	for _, change := range []func(*ticketBinding){
		func(x *ticketBinding) { x.Account++ }, func(x *ticketBinding) { x.Tenant++ }, func(x *ticketBinding) { x.Mode = "online" },
		func(x *ticketBinding) { x.Hub = "other" }, func(x *ticketBinding) { x.Plan = "other" }, func(x *ticketBinding) { x.Release = "other" },
		func(x *ticketBinding) { x.Source = "official" }, func(x *ticketBinding) { x.Publisher = "other" }, func(x *ticketBinding) { x.FileSHA = "repacked" },
		func(x *ticketBinding) { x.ManifestSHA = "changed risks" }, func(x *ticketBinding) { x.Copy = "copy" }, func(x *ticketBinding) { x.Revision++ },
		func(x *ticketBinding) { x.Previous = "new" }, func(x *ticketBinding) { x.Revocations++ }, func(x *ticketBinding) { x.Keys++ },
	} {
		other := b
		change(&other)
		if p.valid(result.Token, other) {
			t.Fatal("ticket accepted a different preview")
		}
	}
	v.Risks[0].Value = "changed locally"
	if p.valid(result.Token, bindOffline(who, v, nil, result.Verification)) {
		t.Fatal("ticket accepted a different risk projection")
	}
	s.now = func() time.Time { return result.ExpiresAt }
	if p.valid(result.Token, b) {
		t.Fatal("expired ticket")
	}
}

func TestPreviewRejectsRevocationTamperingAndIdentityReuse(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, ":memory:")
	a := newAuthority(t)
	s := a.service(t, db)
	check(t, s.ImportKeys(ctx, "flitai", a.certificate(t, a.keys)))
	p := NewPreviews(s, db, deployment.CommunityInventory{Store: db})
	who := Viewer{Account: 3, Tenant: 1}
	v := vectors(t)[0]
	raw := fixture(t, "signed/"+v.Artifact)
	if _, err := p.Offline(ctx, who, fixture(t, "signed/P1-tampered.gpuworks-catalog.tar.gz")); err == nil {
		t.Fatal("tampered archive")
	}
	current, err := s.snapshot(ctx, "flitai")
	check(t, err)
	check(t, db.AcceptCommunityMaterial(ctx, "flitai", current.rows, nil, []marketstate.Binding{{HubID: "flitai", ReleaseID: v.Release, ManifestSHA: digest([]byte("different"))}}))
	if _, err = p.Offline(ctx, who, raw); !errors.Is(err, store.ErrCommunityConflict) {
		t.Fatalf("conflict: %v", err)
	}
	check(t, s.ImportRevocations(ctx, "flitai", a.revocations(t, 1, []Revocation{{PlanID: v.Plan, ReleaseID: v.Release, Reason: "withdrawn", RevokedAt: testNow}})))
	if _, err = p.Offline(ctx, who, raw); !errors.Is(err, ErrRevoked) {
		t.Fatalf("revoked: %v", err)
	}
}

func TestPreviewResourcesMustCoexist(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, ":memory:")
	s := testService(t, db)
	check(t, s.ImportKeys(ctx, "flitai", fixture(t, "keys.json")))
	p := NewPreviews(s, db, deployment.CommunityInventory{Store: db})
	raw := fixture(t, "signed/P1-R12.gpuworks-catalog.tar.gz")
	_, v, err := s.inspectOffline(ctx, "", raw)
	check(t, err)
	sp := v.Catalog.Models[0].Specs[0]
	who := Viewer{Account: 5, Tenant: 1, CanDeploy: true}
	want := func(blockers ...string) {
		t.Helper()
		got, err := p.Offline(ctx, who, raw)
		check(t, err)
		if !slices.Equal(got.Blockers, blockers) {
			t.Fatalf("got blockers %v, want %v", got.Blockers, blockers)
		}
	}
	node := func(id string, mem int64) uint {
		t.Helper()
		n, err := db.RegisterNode(id, "token-"+id, id)
		check(t, err)
		updateGPU(t, db, id, mem)
		return n.ID
	}
	first := node("one", 80)
	want(messages.ErrorCommunityHardware, messages.ErrorCommunityImage, messages.ErrorCommunityWeights)
	updateGPU(t, db, "one", 96)
	want(messages.ErrorCommunityImage, messages.ErrorCommunityWeights)
	image, err := db.UpsertImage(&store.Image{ImageRef: sp.Image, Engine: sp.Engine, Enabled: true})
	check(t, err)
	source := sp.Weights.Sources[0]
	model, err := db.UpsertModel(&store.Model{Source: source.Provider, SourceID: source.RepoID, Revision: source.Revision})
	check(t, err)
	want(messages.ErrorCommunityImage, messages.ErrorCommunityWeights)
	_, err = db.UpsertImageNode(&store.ImageNode{NodeID: first, ImageVersionID: image.ID, State: store.ImageStatePresent})
	check(t, err)
	want(messages.ErrorCommunityWeights)
	second := node("two", 96)
	_, err = db.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: second, State: proto.MFPresent, Path: "/data/two"})
	check(t, err)
	want(messages.ErrorCommunityPlacement)
	_, err = db.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: first, State: proto.MFPresent, Path: "/data/one"})
	check(t, err)
	want()
	who.CanDeploy = false
	want(messages.ErrorCommunityDeploy)
}

func updateGPU(t *testing.T, db *store.Store, uuid string, mem int64) {
	t.Helper()
	ok := true
	check(t, db.UpdateNodeStatus(uuid, proto.NodeStatus{GPUProbeOK: &ok, GPUs: []proto.GPUInfo{{UUID: "gpu-" + uuid, Name: "NVIDIA H20", Vendor: "nvidia", Index: 0, ComputeCapability: "9.0", MemoryTotalBytes: mem << 30, Healthy: true}}}))
	check(t, db.SetNodeState(uuid, store.NodeStateOnline))
}

func TestPreviewSameLabelAndUpgrade(t *testing.T) {
	db := testDB(t, ":memory:")
	s := testService(t, db)
	loadCatalog(t, s)
	ctx := t.Context()
	p := NewPreviews(s, db, deployment.CommunityInventory{Store: db})
	who := Viewer{Account: 3, Tenant: 1}
	hub, catalog, err := p.Plans(ctx, "", "qwen")
	check(t, err)
	if hub != "flitai" || len(catalog.Plans) == 0 {
		t.Fatal("expected signed local catalog")
	}
	raw := fixture(t, "signed/P2-R20.yaml")
	_, v, err := s.inspectOffline(ctx, "", raw)
	check(t, err)
	rows, err := ic.ToFlatStoreModels(v.Catalog)
	check(t, err)
	rows[0].Specs[0].Args = `["--max-model-len","8192"]`
	rows[0].Specs[0].Entrypoint = `["/previous"]`
	rows[0].Specs[0].PreStartScript = "previous script"
	m := v.Manifest
	in := store.VerifiedCommunitySpec{HubID: m.HubID, PlanID: m.PlanID, PublisherID: m.PublisherID, PublisherKind: "individual", ReleaseID: "old", Version: "v0", ManifestSHA: "older", Manifest: []byte("old"), ReceivedFileSHA: "first", Model: rows[0]}
	_, _, err = db.StoreCommunitySpec(in)
	check(t, err)
	got, err := p.Offline(ctx, who, raw)
	check(t, err)
	if got.ExpectedRelease == nil || *got.ExpectedRelease != "old" || got.Revision != 1 || !slices.Contains(got.Diff, Difference{"context_length", "8192", "32768"}) {
		t.Fatalf("missing upgrade diff: %v", got.Diff)
	}
	if slices.ContainsFunc(got.Diff, func(d Difference) bool { return d.Field == "gpus" }) {
		t.Fatal("identical GPU selectors were reported as a change")
	}
	for field, previous := range map[string]string{"entrypoint": `["/previous"]`, "pre_start_script": "previous script"} {
		if !slices.ContainsFunc(got.Diff, func(d Difference) bool { return d.Field == field && d.From == previous && d.To != previous }) {
			t.Fatalf("missing launch diff for %s", field)
		}
	}
	got, err = p.Offline(ctx, who, fixture(t, "signed/P1-R12.gpuworks-catalog.tar.gz"))
	check(t, err)
	if got.ExpectedRelease != nil || len(got.Diff) != 0 {
		t.Fatal("mixed authors")
	}
	copies, err := db.CommunityCopies(ctx)
	check(t, err)
	if len(copies) != 1 || copies[0].ReleaseID != "old" {
		t.Fatal("preview moved the pointer")
	}
}
