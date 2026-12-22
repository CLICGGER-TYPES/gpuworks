package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/pkg/model/modelmetadata"
)

func TestInspectModelDirMetadataWireAndErrors(t *testing.T) {
	dir := t.TempDir()
	writeModel(t, dir, "weights")
	readme := "---\npipeline_tag: text-ranking\n---\n"
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte(readme), 0644); err != nil {
		t.Fatal(err)
	}
	n := &NodeRuntime{}
	raw := mustRaw(t, map[string]any{"path": dir})
	result, err := n.OnRPC(context.Background(), proto.RPCModelInspectDir, raw)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire) != 3 || string(wire["path"]) != string(mustRaw(t, dir)) || len(wire["size_bytes"]) == 0 {
		t.Fatalf("metadata envelope=%s", body)
	}
	var report map[string]any
	if err := json.Unmarshal(wire["report"], &report); err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	const expected = `{"entries":[{"path":".","format":"transformers","files":["model.safetensors"],"tasks":["text-ranking"]}],"tasks":["text-ranking"],"evidence":[{"source":"README.md","field":"pipeline_tag","value":"text-ranking"},{"source":"config.json","field":"architectures","value":"text-generation"}],"repository":true,"config_raw":"{\"architectures\":[\"Qwen3ForCausalLM\"]}","readme":"---\npipeline_tag: text-ranking\n---\n"}`
	if err := json.Unmarshal([]byte(expected), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(report, want) {
		t.Fatalf("metadata wire=%s want=%s", wire["report"], expected)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := n.OnRPC(ctx, proto.RPCModelInspectDir, raw); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation=%v", err)
	}
	if _, err := n.OnRPC(context.Background(), proto.RPCModelInspectDir, mustRaw(t, map[string]any{"path": filepath.Join(dir, "missing")})); err == nil {
		t.Fatal("missing directory accepted")
	}
	if err := os.WriteFile(filepath.Join(dir, "unfinished.part"), []byte("part"), 0644); err != nil {
		t.Fatal(err)
	}
	got := inspectModelDirRPC(t, dir)
	if got.SizeBytes != 0 || !slices.Contains(got.Findings, modelmetadata.Finding{Check: modelmetadata.CheckUnfinishedDownload, Path: "unfinished.part"}) {
		t.Fatalf("unfinished directory inspection=%+v", got)
	}
}

func TestStorageMetadataReconstructsComponentOwnership(t *testing.T) {
	r := newStorageTestRuntime(t)
	root := t.TempDir()
	repo := filepath.Join(root, "pipeline")
	writeModel(t, filepath.Join(repo, "encoder"), "weights")
	if err := os.WriteFile(filepath.Join(repo, "model_index.json"), []byte(`{"_class_name":"ExamplePipeline","encoder":["transformers","Encoder"]}`), 0644); err != nil {
		t.Fatal(err)
	}
	r.applyStorages([]proto.StorageTask{{ID: 2, Name: "models", Type: proto.StorageSharedDir, Path: root}})
	<-r.storage.trigger
	r.checkStorages(context.Background(), true)
	raw := mustRaw(t, map[string]any{"path": filepath.Join(repo, "encoder"), "storage_id": 2})
	result, err := r.OnRPC(context.Background(), proto.RPCModelInspectDir, raw)
	if err != nil {
		t.Fatal(err)
	}
	got := result.(modelmetadata.DirInspection)
	if got.Report.Recognized() || !slices.Contains(got.Findings, modelmetadata.Finding{Check: modelmetadata.CheckModelComponent}) {
		t.Fatalf("storage inspection lost component ownership: %+v", got)
	}
	outside := t.TempDir()
	writeModel(t, outside, "weights")
	if _, err := r.OnRPC(context.Background(), proto.RPCModelInspectDir, mustRaw(t, map[string]any{"path": outside, "storage_id": 2})); err == nil {
		t.Fatal("storage metadata parsing escaped mount")
	}
}

func TestSelectedHubSnapshotInspectsRepositoryBlobs(t *testing.T) {
	r := newStorageTestRuntime(t)
	root := t.TempDir()
	r.fs.onLocalDisk(root)
	r.applyStorages([]proto.StorageTask{{ID: 2, Name: "models", Type: proto.StorageLocal, Path: root}})
	<-r.storage.trigger
	r.checkStorages(context.Background(), true)
	repo := filepath.Join(root, "hub", "models--owner--model")
	writeModel(t, filepath.Join(repo, "blobs"), "linked weights")
	snapshot := filepath.Join(repo, "snapshots", "abc")
	if err := os.MkdirAll(snapshot, 0755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"config.json", "model.safetensors"} {
		if err := os.Symlink(filepath.Join("..", "..", "blobs", name), filepath.Join(snapshot, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, storageID := range []uint{0, 2} {
		result, err := r.OnRPC(context.Background(), proto.RPCModelInspectDir, mustRaw(t, map[string]any{"path": snapshot, "storage_id": storageID, "local_registration": true}))
		if err != nil {
			t.Fatalf("storage %d: %v", storageID, err)
		}
		inspection := result.(modelmetadata.DirInspection)
		if !inspection.Complete() || inspection.StorageID != storageID || inspection.SizeBytes == 0 {
			t.Fatalf("storage %d did not recognize the selected snapshot: %+v", storageID, inspection)
		}
	}
}

// A directory that is gone is coded PATH_NOT_FOUND, locally and on a
// storage, so the server drops a deleted model's record instead of refusing
// for good; a directory that is there but escapes the mount is not.
func TestInspectingAVanishedDirectoryIsPathNotFound(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "gone")
	if _, err := (&NodeRuntime{}).OnRPC(context.Background(), proto.RPCModelInspectDir, mustRaw(t, map[string]string{"path": gone})); !errors.Is(err, proto.ErrPathNotFound) {
		t.Fatalf("local inspection of a vanished directory: %v, want PATH_NOT_FOUND", err)
	}
	r := newStorageTestRuntime(t)
	root := t.TempDir()
	r.applyStorages([]proto.StorageTask{{ID: 2, Name: "models", Type: proto.StorageSharedDir, Path: root}})
	<-r.storage.trigger
	r.checkStorages(context.Background(), true)
	_, err := r.OnRPC(context.Background(), proto.RPCModelInspectDir, mustRaw(t, map[string]any{"path": filepath.Join(root, "gone"), "storage_id": 2}))
	var coded *proto.RPCError
	if !errors.As(err, &coded) || coded.Code != proto.ErrorPathNotFound || coded.Params["path"] != filepath.Join(root, "gone") {
		t.Fatalf("storage inspection of a vanished directory: %v, want PATH_NOT_FOUND with its path", err)
	}
	outside := t.TempDir()
	writeModel(t, outside, "weights")
	for _, path := range []string{outside, filepath.Join(outside, "gone"), root} {
		if _, err := r.OnRPC(context.Background(), proto.RPCModelInspectDir, mustRaw(t, map[string]any{"path": path, "storage_id": 2})); err == nil || errors.Is(err, proto.ErrPathNotFound) {
			t.Fatalf("inspection of %s, not under the mount: %v, want a refusal that is not PATH_NOT_FOUND", path, err)
		}
	}
}
