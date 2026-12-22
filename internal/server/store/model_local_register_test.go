package store

import (
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
)

func TestLocalRegistrationKeepsPendingRemovalAndMetadata(t *testing.T) {
	f := newStorageFixture(t)
	ref := FileRef{StorageID: f.local.ID, NodeID: f.n1.ID}
	const path = "/models/weights"
	model, row, err := f.st.RegisterLocalModel(&Model{Source: "local", SourceID: "weights", Name: "recorded", Meta: `{"model_type":"recorded"}`, WeightBytes: 12}, ref, path, 12, false)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := f.st.BeginNodeFileRemoval(f.local, row, "observed-directory", "existing-operation", path)
	if err != nil {
		t.Fatal(err)
	}
	refresh := func() (*Model, *ModelFile, error) {
		return f.st.RegisterLocalModel(&Model{Source: "local", SourceID: "weights", Name: "refreshed", Meta: `{"model_type":"refreshed"}`, WeightBytes: 24}, ref, path, 24, false)
	}
	if _, _, err := refresh(); !errors.Is(err, ErrCacheDeletionPending) {
		t.Fatalf("refresh while deleting: %v", err)
	}
	got, err := f.st.ModelFileByID(row.ID)
	if err != nil || got.State != proto.MFDeleting || got.TransferID != pending.TransferID || got.RemovalMount != pending.RemovalMount || got.RemovalNodeID != pending.RemovalNodeID || got.Path != path || got.SizeBytes != row.SizeBytes {
		t.Fatalf("pending file changed: %+v %v", got, err)
	}
	stored, err := f.st.GetModel(model.ID)
	if err != nil || stored.Name != model.Name || stored.Meta != model.Meta || stored.WeightBytes != model.WeightBytes {
		t.Fatalf("model metadata changed: %+v %v", stored, err)
	}
	if err := f.st.CompleteCacheDeletion(pending); err != nil {
		t.Fatal(err)
	}
	stored, got, err = refresh()
	if err != nil || stored.ID != model.ID || stored.Name != "refreshed" || stored.WeightBytes != 24 || got.State != proto.MFRegistered || got.SizeBytes != 24 {
		t.Fatalf("normal refresh after confirmation: %+v %+v %v", stored, got, err)
	}
}

func TestRecoverLocalModelDirectoryPreservesOtherCopies(t *testing.T) {
	f := newStorageFixture(t)
	for _, n := range []*Node{f.n1, f.n2} {
		if err := f.st.ApplyStorageStatus(n.ID, proto.StorageStatusReport{Storages: []proto.StorageStatus{
			{ID: f.local.ID, Path: "/models", State: proto.StorageStateReady, Writable: true},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	register := func(node *Node, id, path string) (*Model, error) {
		m, _, err := f.st.RegisterLocalModel(&Model{Source: "local", SourceID: id, Revision: "local", Name: id}, FileRef{StorageID: f.local.ID, NodeID: node.ID}, path, 10, true)
		return m, err
	}
	model, err := register(f.n1, "weights", "/models/team/model")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/models/team", "/models/team/model", "/models/team/model/child"} {
		var occupied *ModelFilePathOccupiedError
		if _, err := register(f.n1, "another", path); !errors.As(err, &occupied) || occupied.ModelID != model.ID {
			t.Fatalf("path %s: %v", path, err)
		}
	}
	var taken *ModelRegisteredError
	if _, err := register(f.n1, "weights", "/models/another"); !errors.As(err, &taken) {
		t.Fatalf("same identity at another path: %v", err)
	}
	for _, path := range []string{"/models-other/model", "/models", "/models/files", "/models/.gpuworks/apps"} {
		if _, err := register(f.n1, "reserved", path); !errors.Is(err, ErrStateChanged) {
			t.Fatalf("protected path %s: %v", path, err)
		}
	}
	other, err := register(f.n2, "weights", "/models/another")
	if err != nil || other.ID != model.ID {
		t.Fatalf("other node: %v, %v", other, err)
	}
	row, err := f.st.ModelFileAt(FileRef{StorageID: f.local.ID, ModelID: model.ID, NodeID: f.n1.ID})
	if err != nil || row.Path != "/models/team/model" {
		t.Fatalf("original copy: %v, %v", row, err)
	}
}

func TestLocalRecoveryRejectsOverlappingStoragesAndConflictingArchitectures(t *testing.T) {
	f := newStorageFixture(t)
	const root = "/models"
	team, err := f.st.CreateStorage(&Storage{Name: "team", Type: proto.StorageLocal, Path: root + "/team", Enabled: true, AllNodes: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range []*Node{f.n1, f.n2} {
		if err := f.st.ApplyStorageStatus(node.ID, proto.StorageStatusReport{Storages: []proto.StorageStatus{{ID: f.local.ID, Path: root, State: proto.StorageStateReady}, {ID: team.ID, Path: team.Path, State: proto.StorageStateReady}}}); err != nil {
			t.Fatal(err)
		}
	}
	reg := func(node *Node, storage *Storage, id, path, arch string) (*Model, error) {
		m, _, err := f.st.RegisterLocalModel(&Model{Source: "local", SourceID: id, Name: id, Revision: "local", Arch: arch}, FileRef{StorageID: storage.ID, NodeID: node.ID}, path, 10, true)
		return m, err
	}
	const dir = "/models/team/org/weights"
	original, err := reg(f.n1, team, "weights", dir, "Llama")
	if err != nil {
		t.Fatal(err)
	}
	// Older rows may store this path relative to the nested root.
	if err := f.st.db.Model(&ModelFile{}).Where("model_id = ?", original.ID).Update("path", "org/weights").Error; err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dir, dir + "/child", "/models/team/org"} {
		var occupied *ModelFilePathOccupiedError
		if _, err := reg(f.n1, f.local, "overlap", path, "Llama"); !errors.As(err, &occupied) || occupied.ModelID != original.ID {
			t.Fatalf("%s: %v", path, err)
		}
	}
	// The repository's ordinary registration and attach-existing-path workflows
	// must not be able to claim the same directory behind the recovery view.
	alias := &Model{Source: "local", SourceID: "alias", Name: "alias", Revision: "local", Arch: "Llama"}
	ref := FileRef{StorageID: f.local.ID, NodeID: f.n1.ID}
	var occupied *ModelFilePathOccupiedError
	if _, _, err := f.st.RegisterLocalModel(alias, ref, dir, 10, false); !errors.As(err, &occupied) {
		t.Fatalf("ordinary registration: %v", err)
	}
	alias, err = f.st.UpsertModel(&Model{Source: "local", SourceID: "legacy", Name: "legacy", Revision: "local"})
	if err != nil {
		t.Fatal(err)
	}
	ref.ModelID = alias.ID
	if _, err := f.st.RegisterModelFile(ref, dir, 10); !errors.As(err, &occupied) {
		t.Fatalf("attach path: %v", err)
	}
	// Existing databases may already have both owners. Neither row can be evicted.
	if err := f.st.db.Create(&ModelFile{ModelID: alias.ID, StorageID: ref.StorageID, NodeID: ref.NodeID, Path: dir, State: proto.MFRegistered}).Error; err != nil {
		t.Fatal(err)
	}
	for _, owner := range []FileRef{ref, {StorageID: team.ID, NodeID: f.n1.ID, ModelID: original.ID}} {
		if err := f.st.CheckModelFileEviction(owner); !errors.As(err, &occupied) {
			t.Fatalf("legacy overlapping copy: %v", err)
		}
	}
	var taken *ModelSourceIDTakenError
	if _, err := reg(f.n2, f.local, "weights", dir, "Whisper"); !errors.As(err, &taken) || taken.ModelID != original.ID {
		t.Fatalf("different architecture: %v", err)
	}
	same, err := reg(f.n2, f.local, "weights", dir, "Llama")
	if err != nil || same.ID != original.ID {
		t.Fatalf("matching architecture: %v %v", same, err)
	}
}

func TestLocalRecoveryProtectsSharedMount(t *testing.T) {
	f := newStorageFixture(t)
	if err := f.st.ApplyStorageStatus(f.n1.ID, proto.StorageStatusReport{Storages: []proto.StorageStatus{{ID: f.local.ID, Path: "/local"}, {ID: f.nfs.ID, Path: "/local/nested/library"}}}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/local/nested", "/local/nested/library/model"} {
		ref := FileRef{NodeID: f.n1.ID, StorageID: f.local.ID, ModelID: f.model.ID}
		if _, err := f.st.RegisterModelFile(ref, path, 10); !errors.Is(err, ErrSharedStorageBoundary) {
			t.Fatalf("register %s: %v", path, err)
		}
		row, err := f.st.UpsertModelFile(&ModelFile{ModelID: ref.ModelID, NodeID: ref.NodeID, StorageID: ref.StorageID, Path: path, State: proto.MFPresent})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.st.CheckModelFileEviction(ref); !errors.Is(err, ErrSharedStorageBoundary) {
			t.Fatalf("evict %s: %v", path, err)
		}
		if err := f.st.DeleteModelFileRow(row.ID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLocalModelTransferRejectsRecoveredDirectoryAcrossStorages(t *testing.T) {
	f := newStorageFixture(t)
	outer, err := f.st.CreateStorage(&Storage{Name: "outer", Type: proto.StorageLocal, AllNodes: true, Enabled: true, Path: "/review/outer"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	inner, err := f.st.CreateStorage(&Storage{Name: "inner", Type: proto.StorageLocal, AllNodes: true, Enabled: true, Path: "/review/outer/inner"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.report(t, f.n1, proto.StorageStatus{ID: outer.ID, Path: outer.Path, State: proto.StorageStateReady})
	model, row, err := f.st.RegisterLocalModel(&Model{Source: "local", SourceID: "recovered"}, FileRef{NodeID: f.n1.ID, StorageID: outer.ID}, "/review/outer/inner/weights", 10, true)
	if err != nil {
		t.Fatal(err)
	}
	ref := FileRef{ModelID: f.model.ID, NodeID: f.n1.ID, StorageID: inner.ID}
	automatic := func(ref FileRef, path string) (*ModelFile, error) { return f.st.EnsureModelAcquisition(ref, path, 0) }
	for _, prepare := range []func(FileRef, string) (*ModelFile, error){f.st.PrepareModelDownload, f.st.PrepareModelCopy, f.st.PrepareModelPeerSync, automatic} {
		var occupied *ModelFilePathOccupiedError
		if _, err := prepare(ref, "weights"); !errors.As(err, &occupied) || occupied.ModelID != model.ID {
			t.Fatalf("expected recovered model as directory owner, got %v", err)
		}
		if _, err := f.st.ModelFileAt(ref); !errors.Is(err, ErrNotFound) {
			t.Fatalf("conflicting transfer left a row: %v", err)
		}
	}
	if err := f.st.CheckModelFileRowEviction(row.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := automatic(ref, "unrelated"); err != nil {
		t.Fatal(err)
	}
}
