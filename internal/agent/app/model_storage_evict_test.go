package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/pkg/model/modelmetadata"
)

func TestNodeModelEvictionUsesSelectedStorage(t *testing.T) {
	r := newStorageTestRuntime(t)
	first, second := r.ModelsRoot(), t.TempDir()
	r.applyStorages([]proto.StorageTask{{ID: 1, Type: proto.StorageLocal, Path: first}, {ID: 2, Type: proto.StorageLocal, Path: second}})
	for _, dir := range []string{first, second} {
		writeModel(t, filepath.Join(dir, "model"), dir)
	}
	for _, bad := range []map[string]any{{"path": "model"}, {"storage_id": 2, "storage_path": filepath.Join(first, "model")}, {"storage_id": 3, "storage_path": "model"}, {"storage_id": 2, "storage_path": "."}} {
		if _, err := r.OnRPC(context.Background(), proto.RPCModelEvict, mustRaw(t, bad)); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	if _, err := r.OnRPC(context.Background(), proto.RPCModelEvict, mustRaw(t, map[string]any{"storage_id": 2, "storage_path": "model"})); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(second, "model")); !os.IsNotExist(err) {
		t.Fatalf("selected directory: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(first, "model", "model.safetensors")); err != nil || string(data) != first {
		t.Fatalf("other storage changed: %q %v", data, err)
	}
}

func TestNodeRemovalRejectsPreviewPreparation(t *testing.T) {
	r := newStorageTestRuntime(t)
	root := t.TempDir()
	target := filepath.Join(root, "weights")
	writeModel(t, target, "fixture")
	r.applyStorages([]proto.StorageTask{{ID: 5, Type: proto.StorageLocal, Path: root}})
	p := mustRaw(t, proto.ModelEvictParams{StorageID: 5, StoragePath: target, ExpectedRoot: root})
	// Even a server holding stale capabilities must fail before it can
	// persist an operation ID without the original mount.
	if _, err := r.OnRPC(t.Context(), "storage.node-file-removal.observe-generation", p); !errors.Is(err, proto.ErrRPCUnknownMethod) {
		t.Errorf("preview preparation: %v", err)
	}
	result, err := r.OnRPC(t.Context(), proto.RPCNodeFileRemovalPrepare, p)
	if err != nil {
		t.Fatal(err)
	}
	observed, ok := result.(proto.NodeFileRemovalObservation)
	if !ok || len(observed.Mount) != 64 || len(observed.Identity) != 64 {
		t.Fatalf("bound preparation: %+v", result)
	}
	if got, err := os.ReadFile(filepath.Join(target, "model.safetensors")); err != nil || string(got) != "fixture" {
		t.Fatalf("preparation touched the live copy: %q %v", got, err)
	}
}

func TestNodeRemovalPreparationClassifiesTargetErrors(t *testing.T) {
	r := newStorageTestRuntime(t)
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	r.applyStorages([]proto.StorageTask{
		{ID: 5, Type: proto.StorageLocal, Path: dir},
		{ID: 6, Type: proto.StorageLocal, Path: missing},
	})
	for _, tc := range []struct {
		name   string
		id     uint
		root   string
		target string
		field  string
		value  any
	}{
		{name: "unconfigured storage", id: 4, root: dir, target: "weights", field: "storage_id", value: uint(4)},
		{name: "outside storage", id: 5, root: dir, target: "../weights", field: "path", value: "../weights"},
		{name: "storage root", id: 5, root: dir, target: dir, field: "path", value: dir},
		{name: "missing on disk", id: 6, root: missing, target: "weights"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := proto.ModelEvictParams{StorageID: tc.id, StoragePath: tc.target, ExpectedRoot: tc.root}
			_, err := r.OnRPC(t.Context(), proto.RPCNodeFileRemovalPrepare, mustRaw(t, p))
			var rpc *proto.RPCError
			if tc.field == "" {
				if !errors.Is(err, os.ErrNotExist) || errors.As(err, &rpc) {
					t.Fatalf("missing path should retain its filesystem error: %v", err)
				}
				return
			}
			if !errors.As(err, &rpc) || rpc.Code != proto.ErrorModelFileChanged || rpc.Params[tc.field] != tc.value {
				t.Fatalf("preparation error = %v, expected %s with %s=%v", err, proto.ErrorModelFileChanged, tc.field, tc.value)
			}
		})
	}
}

func TestBoundNodeRemovalChecksIdentityBeforeStoppingWriters(t *testing.T) {
	r := newStorageTestRuntime(t)
	root := t.TempDir()
	r.applyStorages([]proto.StorageTask{{ID: 5, Type: proto.StorageLocal, Path: root}})
	r.storage.eviction.remove = func(_ context.Context, _ string, before func() (bool, error), _ func() error) error {
		_, err := before()
		if err == nil {
			t.Error("unverified removal reached the writer cancellation step")
		}
		return err
	}
	r.storage.eviction.dropWaiting = func(string) {
		t.Error("unverified removal attempted to drop a waiting download")
	}
	params := proto.ModelEvictParams{StorageID: 5, StoragePath: "weights", ExpectedRoot: root}
	observed, err := r.OnRPC(t.Context(), proto.RPCNodeFileRemovalPrepare, mustRaw(t, params))
	if err != nil {
		t.Fatal(err)
	}
	operation, err := proto.NewNodeFileRemovalID(observed.(proto.NodeFileRemovalObservation).Mount)
	if err != nil {
		t.Fatal(err)
	}
	p := proto.ConfirmedNodeFileRemovalParams{
		StorageCacheEvictParams: proto.StorageCacheEvictParams{ModelEvictParams: params, EvictionID: operation},
		Identity:                strings.Repeat("0", 64),
	}
	if _, err := r.OnRPC(context.Background(), proto.RPCNodeFileRemoveConfirmed, mustRaw(t, p)); !errors.Is(err, &proto.RPCError{Code: proto.ErrorModelFileChanged}) {
		t.Fatalf("bound removal: %v", err)
	}
}

func TestVerifyNodeRemovalChecksTheOriginalMountBeforeAndAfterAbsence(t *testing.T) {
	for _, tc := range []struct {
		name, opened, configured string
		reads                    int
	}{
		{name: "replacement mount", opened: "replacement", configured: "replacement"},
		{name: "rebound during inspection", opened: "original", configured: "replacement", reads: 1},
		{name: "original mount", opened: "original", configured: "original", reads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			err := verifyNodeRemovalMount("original", tc.opened, func() error {
				reads++
				return nil
			}, func() (string, error) { return tc.configured, nil })
			if (err == nil) != (tc.configured == "original") || reads != tc.reads {
				t.Fatalf("verification error %v, presence checks %d, want %d", err, reads, tc.reads)
			}
		})
	}
}

func TestLocalStorageRegistrationRecognizesPipelineComponent(t *testing.T) {
	r := newStorageTestRuntime(t)
	root := t.TempDir()
	r.fs.onLocalDisk(root)
	r.applyStorages([]proto.StorageTask{{ID: 17, Name: "test", Type: proto.StorageLocal, Path: root}})
	<-r.storage.trigger
	r.checkStorages(context.Background(), true)
	standalone := filepath.Join(root, "standalone")
	component := filepath.Join(root, "pipeline", "encoder")
	writeModel(t, standalone, "weights")
	writeModel(t, component, "component")
	if err := os.WriteFile(filepath.Join(filepath.Dir(component), "model_index.json"), []byte(`{"_class_name":"ExamplePipeline","encoder":["transformers","Encoder"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	parse := func(dir string, storageID uint) bool {
		t.Helper()
		result, err := r.OnRPC(context.Background(), proto.RPCModelInspectDir, mustRaw(t, map[string]any{"path": dir, "storage_id": storageID, "local_registration": true}))
		if err != nil {
			t.Fatal(err)
		}
		return result.(modelmetadata.DirInspection).Complete()
	}
	if !parse(standalone, 17) {
		t.Fatal("rejected complete model")
	}
	if parse(component, 17) {
		t.Fatal("accepted a component as a standalone model")
	}
	if parse(component, 0) {
		t.Fatal("ordinary registration accepted a known storage's component")
	}
	pipe := filepath.Dir(component)
	r.applyStorages([]proto.StorageTask{{ID: 17, Name: "pipeline", Type: proto.StorageLocal, Path: pipe}})
	<-r.storage.trigger
	r.checkStorages(context.Background(), true)
	if parse(component, 17) {
		t.Fatal("accepted component when pipeline is the storage root")
	}
}

func TestNodeModelEvictionProtectsNestedSharedMount(t *testing.T) {
	r := newStorageTestRuntime(t)
	local := t.TempDir()
	shared := filepath.Join(local, "group", "library")
	dir := filepath.Join(shared, "model")
	writeModel(t, dir, "shared")
	r.applyStorages([]proto.StorageTask{{ID: 1, Type: proto.StorageLocal, Path: local}, {ID: 2, Type: proto.StorageSharedDir, Path: shared}})
	if err := os.Symlink(shared, filepath.Join(local, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"group", "group/library/model", "alias/model"} {
		if _, err := r.OnRPC(context.Background(), proto.RPCModelEvict, mustRaw(t, proto.ModelEvictParams{StorageID: 1, StoragePath: path})); err == nil {
			t.Fatalf("accepted shared path %s", path)
		}
		if _, err := os.Stat(filepath.Join(dir, "model.safetensors")); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNodeModelEvictionRejectsAliasedRoot(t *testing.T) {
	r := newStorageTestRuntime(t)
	realRoot := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(realRoot, alias); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(realRoot, "weights")
	writeModel(t, dir, "retained")
	r.applyStorages([]proto.StorageTask{{ID: 23, Type: proto.StorageLocal, Path: alias}})
	if _, err := r.OnRPC(context.Background(), proto.RPCModelEvict, mustRaw(t, map[string]any{"storage_id": 23, "storage_path": "weights"})); err == nil {
		t.Fatal("accepted symlinked storage root")
	}
	if data, err := os.ReadFile(filepath.Join(dir, "model.safetensors")); err != nil || string(data) != "retained" {
		t.Fatalf("weights changed: %q %v", data, err)
	}
	r.applyStorages([]proto.StorageTask{{ID: 23, Type: proto.StorageNFSCache, Path: alias, CachePath: realRoot}})
	if _, err := r.OnRPC(context.Background(), proto.RPCModelEvict, mustRaw(t, map[string]any{"storage_id": 23, "storage_path": dir, "expected_root": "/previous/cache"})); err == nil {
		t.Fatal("accepted stale cache root")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := r.OnRPC(context.Background(), proto.RPCModelEvict, mustRaw(t, map[string]any{"storage_id": 23, "storage_path": dir, "expected_root": realRoot})); err != nil {
		t.Fatalf("valid cache cleanup with an unavailable share: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("cache not removed: %v", err)
	}
}

func TestStorageCacheEvictionReplayPreservesReplacement(t *testing.T) {
	for _, storageType := range []string{proto.StorageLocal, proto.StorageNFSCache} {
		t.Run(storageType, func(t *testing.T) {
			r := newStorageTestRuntime(t)
			root := t.TempDir()
			target := filepath.Join(root, "weights")
			task := proto.StorageTask{ID: 5, Type: storageType, Path: root}
			if storageType == proto.StorageNFSCache {
				task.Path, task.CachePath = filepath.Join(t.TempDir(), "offline"), root
			}
			r.applyStorages([]proto.StorageTask{task})
			p := proto.StorageCacheEvictParams{ModelEvictParams: proto.ModelEvictParams{StorageID: 5, StoragePath: target, ExpectedRoot: root}, EvictionID: "one-cache"}
			writeModel(t, target, "original")
			evict := func() {
				result, err := r.OnRPC(context.Background(), proto.RPCCacheEvict, mustRaw(t, p))
				if err != nil || result != (proto.CacheEvictResult{Path: target, Removed: true, EvictionID: p.EvictionID}) {
					t.Fatalf("cache acknowledgement: %+v %v", result, err)
				}
			}
			evict()
			if _, err := os.Stat(target); !os.IsNotExist(err) {
				t.Fatalf("original retained: %v", err)
			}
			writeModel(t, target, "replacement")
			evict()
			if got, err := os.ReadFile(filepath.Join(target, "model.safetensors")); err != nil || string(got) != "replacement" {
				t.Fatalf("retry: %q %v", got, err)
			}
		})
	}
}

func TestConfirmedLocalRemovalSeparatesLostRequestAndLostReply(t *testing.T) {
	r := newStorageTestRuntime(t)
	root := t.TempDir()
	target := filepath.Join(root, "weights")
	backup := filepath.Join(root, "original")
	r.applyStorages([]proto.StorageTask{{ID: 5, Type: proto.StorageLocal, Path: root}})
	writeModel(t, target, "original weights")
	ctx := context.Background()
	params := proto.ModelEvictParams{StorageID: 5, StoragePath: target, ExpectedRoot: root}
	observed, err := r.OnRPC(ctx, proto.RPCNodeFileRemovalPrepare, mustRaw(t, params))
	if err != nil {
		t.Fatal(err)
	}
	observation := observed.(proto.NodeFileRemovalObservation)
	operation, err := proto.NewNodeFileRemovalID(observation.Mount)
	if err != nil {
		t.Fatal(err)
	}
	request := proto.ConfirmedNodeFileRemovalParams{
		StorageCacheEvictParams: proto.StorageCacheEvictParams{ModelEvictParams: params, EvictionID: operation},
		Identity:                observation.Identity, RequireStandalone: true,
	}
	if err := os.Rename(target, backup); err != nil {
		t.Fatal(err)
	}
	writeModel(t, filepath.Join(target, "first"), "first replacement")
	writeModel(t, filepath.Join(target, "second"), "second replacement")
	remove := func() (any, error) {
		return r.OnRPC(ctx, proto.RPCNodeFileRemoveConfirmed, mustRaw(t, request))
	}
	if _, err := remove(); !errors.Is(err, &proto.RPCError{Code: proto.ErrorModelFileChanged}) {
		t.Fatalf("the first delivered request accepted a replacement: %v", err)
	}
	for path, want := range map[string]string{backup: "original weights", filepath.Join(target, "first"): "first replacement", filepath.Join(target, "second"): "second replacement"} {
		if data, err := os.ReadFile(filepath.Join(path, "model.safetensors")); err != nil || string(data) != want {
			t.Fatalf("%s: %q, %v", path, data, err)
		}
	}
	if err := os.Rename(target, filepath.Join(root, "replacement")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backup, target); err != nil {
		t.Fatal(err)
	}
	if _, err := remove(); err != nil {
		t.Fatalf("the confirmed original was not removed: %v", err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("the confirmed original remains: %v", err)
	}
	writeModel(t, target, "after the lost reply")
	if got, err := remove(); err != nil || got != (proto.CacheEvictResult{Path: target, Removed: true, EvictionID: request.EvictionID}) {
		t.Fatalf("receipt retry: %+v %v", got, err)
	}
	if data, err := os.ReadFile(filepath.Join(target, "model.safetensors")); err != nil || string(data) != "after the lost reply" {
		t.Fatalf("the receipt retry touched the new model: %q %v", data, err)
	}
}

func TestConfirmedNodeRemovalRetryRequiresOriginalDisk(t *testing.T) {
	for _, name := range []string{"witnessed", "legacy"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			r := newStorageTestRuntime(t)
			base := t.TempDir()
			dir := filepath.Join(base, "configured")
			target := filepath.Join(dir, "weights")
			writeModel(t, target, "staged fixture")
			r.applyStorages([]proto.StorageTask{{ID: 5, Type: proto.StorageLocal, Path: dir}})
			params := proto.ModelEvictParams{StorageID: 5, ExpectedRoot: dir, StoragePath: target}
			result, err := r.OnRPC(ctx, proto.RPCNodeFileRemovalPrepare, mustRaw(t, params))
			if err != nil {
				t.Fatal(err)
			}
			observation := result.(proto.NodeFileRemovalObservation)
			operation := "preview-token"
			if name == "witnessed" {
				operation, err = proto.NewNodeFileRemovalID(observation.Mount)
				if err != nil {
					t.Fatal(err)
				}
			}
			p := proto.StorageCacheEvictParams{ModelEvictParams: params, EvictionID: operation}
			request := proto.ConfirmedNodeFileRemovalParams{StorageCacheEvictParams: p, Identity: observation.Identity}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			state, err := os.OpenRoot(r.stateDir)
			if err != nil {
				t.Fatal(err)
			}
			defer state.Close()
			receipt := cacheEvictionReceipt(target, operation)
			interrupted := errors.New("cleanup interrupted after detach")
			if err := removeCacheWithReceipt(ctx, root, state, "weights", receipt, func(string) error { return interrupted }); !errors.Is(err, interrupted) {
				t.Fatalf("stage fixture: %v", err)
			}
			original := filepath.Join(base, "original")
			if err := os.Rename(dir, original); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			changed := &proto.RPCError{Code: proto.ErrorModelFileChanged}
			if _, err := r.OnRPC(ctx, proto.RPCNodeFileRemovalVerify, mustRaw(t, p)); !errors.Is(err, changed) {
				t.Errorf("replacement disk verification: %v", err)
			}
			if _, err := r.OnRPC(ctx, proto.RPCNodeFileRemoveConfirmed, mustRaw(t, request)); !errors.Is(err, changed) {
				t.Errorf("replacement disk retry: %v", err)
			}
			if got, err := os.ReadFile(filepath.Join(original, receipt, "data", "model.safetensors")); err != nil || string(got) != "staged fixture" {
				t.Fatalf("original staged bytes changed: %q %v", got, err)
			}
			if err := os.Remove(dir); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(original, dir); err != nil {
				t.Fatal(err)
			}
			want := proto.CacheEvictResult{Path: target, Removed: true, EvictionID: operation}
			if got, err := r.OnRPC(ctx, proto.RPCNodeFileRemoveConfirmed, mustRaw(t, request)); err != nil || got != want {
				t.Fatalf("original disk retry: %+v %v", got, err)
			}
			if _, err := os.Stat(filepath.Join(dir, receipt, "data")); !os.IsNotExist(err) {
				t.Fatalf("staged directory remains: %v", err)
			}
			if name == "witnessed" {
				if got, err := r.OnRPC(ctx, proto.RPCNodeFileRemovalVerify, mustRaw(t, p)); err != nil || got != want {
					t.Fatalf("original disk verification: %+v %v", got, err)
				}
			}
		})
	}
}
