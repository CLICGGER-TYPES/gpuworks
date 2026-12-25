package marketplace

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type installedOriginal struct {
	ImportStore
	raw []byte
}

func (o installedOriginal) Received(file string) ([]byte, error) {
	if digest(o.raw) != file {
		return nil, ErrMismatch
	}
	return o.raw, nil
}

func TestCommunityCatalogResourceChecks(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, ":memory:")
	s := testService(t, db)
	loadCatalog(t, s)
	inv := deployment.CommunityInventory{Store: db}
	p := NewPreviews(s, db, inv)
	x, err := s.snapshot(ctx, "flitai")
	check(t, err)
	idx, err := x.current(testNow)
	check(t, err)
	plan := idx.Plans[0]
	d, err := x.detail(testNow, plan, fixture(t, "signed/"+vectors(t)[0].Detail))
	check(t, err)
	original := fixture(t, "signed/"+vectors(t)[0].Artifact)
	p.imports = installedOriginal{raw: original}
	installed, err := p.installedSpec(x, plan, d, digest(original))
	check(t, err)
	if installed == nil || installed.Image != d.Image {
		t.Fatal("verified local artifact not used")
	}
	spec := *installed
	unrelated := fixture(t, "signed/"+vectors(t)[1].Artifact)
	p.imports = installedOriginal{raw: unrelated}
	if _, err = p.installedSpec(x, plan, d, digest(unrelated)); err == nil {
		t.Fatal("accepted another publisher's same-name original")
	}
	node := func(name string, mem int64) uint {
		n, e := db.RegisterNode(name, "token-"+name, name)
		check(t, e)
		updateGPU(t, db, name, mem)
		return n.ID
	}
	access := dto.CommunityCatalogAccess{Nodes: true, Images: true, Models: true}
	verify := func(spec *ic.InferenceSpec, card, memory, image, weights, placement string) {
		t.Helper()
		gpus, e := inv.CatalogGPUs(ctx)
		check(t, e)
		result, e := p.resourceChecks(ctx, &plan, d, spec, access, plan.clusterFit(gpus))
		check(t, e)
		if result.CardCount.State != card || result.VRAM.State != memory || result.Image.State != image || result.Weights.State != weights || result.Placement.State != placement || result.DeploymentPermission.Code != messages.ErrorCommunityDeploy {
			t.Fatalf("unexpected checks: %+v", result)
		}
	}
	const yes, no, unknown = "match", "mismatch", "unknown"
	verify(nil, unknown, unknown, no, no, unknown)
	one := node("one", 80)
	verify(nil, unknown, unknown, no, no, unknown)
	verify(&ic.InferenceSpec{Weights: spec.Weights, WeightBytes: 96 << 30}, unknown, no, no, no, no)
	verify(&ic.InferenceSpec{Weights: spec.Weights, MultiNode: &parallelism.MultiNodeShape{Nodes: 2, TP: 2, PP: 1}}, no, unknown, no, no, unknown)
	updateGPU(t, db, "one", 96)
	verify(&spec, yes, yes, no, no, unknown)
	image, err := db.UpsertImage(&store.Image{ImageRef: spec.Image, Engine: spec.Engine, Enabled: true})
	check(t, err)
	_, err = db.UpsertImageNode(&store.ImageNode{NodeID: one, ImageVersionID: image.ID, State: store.ImageStatePresent})
	check(t, err)
	verify(&spec, yes, yes, yes, no, unknown)
	source := spec.Weights.Sources[0]
	model, err := db.UpsertModel(&store.Model{Source: source.Provider, SourceID: source.RepoID, Revision: source.Revision})
	check(t, err)
	two := node("two", 96)
	_, err = db.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: two, State: proto.MFPresent, Path: "/data/two"})
	check(t, err)
	verify(&spec, yes, yes, yes, yes, no)
	_, err = db.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: one, State: proto.MFPresent, Path: "/data/one"})
	check(t, err)
	verify(&spec, yes, yes, yes, yes, yes)
	verify(nil, unknown, unknown, yes, unknown, unknown)
	access.Images, access.Models = false, false
	verify(&spec, yes, yes, unknown, unknown, unknown)
	access.Nodes = false
	verify(&spec, unknown, unknown, unknown, unknown, unknown)
	check(t, db.SetNodeState("one", store.NodeStateOffline))
	check(t, db.SetNodeState("two", store.NodeStateOffline))
	cards, err := inv.CatalogGPUs(ctx)
	check(t, err)
	if len(cards) != 0 {
		t.Fatalf("observed offline GPUs: %v", cards)
	}
}
