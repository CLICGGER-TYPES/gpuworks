package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
)

func TestSharedRemovalPrepareKeepsTheOriginalBinding(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	p := proto.ConfirmedStorageRemoveParams{
		StorageRemoveParams: proto.StorageRemoveParams{StorageID: 2, RelPath: "weights"},
		Mount:               "mounted-share",
		RemovalID:           "current-operation",
		RequireStandalone:   true,
	}
	if err := bindSharedRemoval(root, p, p.RelPath); err != nil {
		t.Fatal(err)
	}
	if err := bindSharedRemoval(root, p, p.RelPath); err != nil {
		t.Fatalf("unchanged preparation: %v", err)
	}
	p.RequireStandalone = false
	if err := bindSharedRemoval(root, p, p.RelPath); !errors.Is(err, &proto.RPCError{Code: proto.ErrorModelFileChanged}) {
		t.Fatalf("changed preparation: %v", err)
	}
	p.RemovalID = "previous-agent"
	if err := writeSharedRemovalFile(root, sharedRemovalMarker(p), ""); err != nil {
		t.Fatal(err)
	}
	if err := bindSharedRemoval(root, p, p.RelPath); !errors.Is(err, &proto.RPCError{Code: proto.ErrorModelFileChanged}) {
		t.Fatalf("legacy witness became a bound operation: %v", err)
	}
	// An older witness proves absence without a local journal or a writer.
	if err := removePreparedShare(context.Background(), root, "", filepath.Join(dir, p.RelPath), p.RelPath, "legacy-config", p.Mount, p); err != nil {
		t.Fatalf("read-only acknowledgement: %v", err)
	}
}

func TestConfirmedSharedRemovalRejectsChangedMountAndRecognizesReceipt(t *testing.T) {
	r := newStorageTestRuntime(t)
	ctx := context.Background()
	original, replacement := t.TempDir(), t.TempDir()
	for root, content := range map[string]string{original: "old", replacement: "other"} {
		writeModel(t, filepath.Join(root, "weights"), content)
	}
	configure := func(root string) {
		r.applyStorages([]proto.StorageTask{{ID: 2, Name: "shared", Type: proto.StorageSharedDir, Path: root}})
		<-r.storage.trigger
		r.checkStorages(ctx, true)
	}
	confirmed := proto.ConfirmedStorageRemoveParams{
		StorageRemoveParams: proto.StorageRemoveParams{StorageID: 2, RelPath: "weights"},
		Mount:               proto.StorageRemovalMount(proto.StorageSharedDir, original, "", false),
		RemovalID:           "selected-copy",
	}
	configure(original)
	prepared, err := r.OnRPC(ctx, proto.RPCStorageRemovalPrepare, mustRaw(t, confirmed))
	if err != nil {
		t.Fatal(err)
	}
	confirmed.Mount = prepared.(proto.StorageRemovalObservation).Mount
	configure(replacement)
	if _, err := r.OnRPC(ctx, proto.RPCStorageRemoveTarget, mustRaw(t, confirmed)); !errors.Is(err, &proto.RPCError{Code: proto.ErrorModelFileChanged}) {
		t.Fatalf("changed mount result: %v", err)
	}
	for _, root := range []string{original, replacement} {
		if _, err := os.Stat(filepath.Join(root, "weights")); err != nil {
			t.Fatalf("mount switch removed data from %s: %v", root, err)
		}
	}
	configure(original)
	got, err := r.OnRPC(ctx, proto.RPCStorageRemoveTarget, mustRaw(t, confirmed))
	if want := (proto.ConfirmedStorageRemoveResult{Removed: "weights", RemovalID: confirmed.RemovalID}); err != nil || got != want {
		t.Fatalf("acknowledgement = %+v %v, want %+v", got, err, want)
	}
	if _, err := os.Stat(filepath.Join(original, "weights")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("confirmed copy was not removed: %v", err)
	}
	writeModel(t, filepath.Join(original, "weights"), "later copy")
	if _, err := r.OnRPC(ctx, proto.RPCStorageRemoveTarget, mustRaw(t, confirmed)); err != nil {
		t.Fatalf("acknowledgement replay: %v", err)
	}
	if _, err := os.Stat(filepath.Join(original, "weights")); err != nil {
		t.Fatalf("replaying the receipt removed a later copy: %v", err)
	}
}

func TestConfirmedSharedRemovalRejectsReplacementAtSamePath(t *testing.T) {
	r := newStorageTestRuntime(t)
	ctx := context.Background()
	base := t.TempDir()
	root, old := filepath.Join(base, "mounted"), filepath.Join(base, "unmounted")
	writeModel(t, filepath.Join(root, "weights"), "original")
	r.applyStorages([]proto.StorageTask{{ID: 2, Name: "shared", Type: proto.StorageSharedDir, Path: root}})
	<-r.storage.trigger
	r.checkStorages(ctx, true)
	p := proto.ConfirmedStorageRemoveParams{StorageRemoveParams: proto.StorageRemoveParams{StorageID: 2, RelPath: "weights"}, Mount: proto.StorageRemovalMount(proto.StorageSharedDir, root, "", false), RemovalID: "same-path"}
	prepared, err := r.OnRPC(ctx, proto.RPCStorageRemovalPrepare, mustRaw(t, p))
	if err != nil {
		t.Fatal(err)
	}
	p.Mount = prepared.(proto.StorageRemovalObservation).Mount
	if err := os.Rename(root, old); err != nil {
		t.Fatal(err)
	}
	writeModel(t, filepath.Join(root, "weights"), "replacement")
	refuse := func(method string) {
		if _, err := r.OnRPC(ctx, method, mustRaw(t, p)); !errors.Is(err, &proto.RPCError{Code: proto.ErrorModelFileChanged}) {
			t.Fatalf("%s returned %v", method, err)
		}
	}
	refuse(proto.RPCStorageRemoveTarget)
	r.checkStorages(ctx, true)
	refuse(proto.RPCStorageRemoveTarget)
	refuse(proto.RPCStorageRemovalVerify)
	for path, want := range map[string]string{old: "original", root: "replacement"} {
		got, err := os.ReadFile(filepath.Join(path, "weights", "model.safetensors"))
		if err != nil || string(got) != want {
			t.Fatalf("%s: %q %v", path, got, err)
		}
	}
	// The surviving node can see the original share at a different path.
	r.applyStorages([]proto.StorageTask{{ID: 2, Name: "shared", Type: proto.StorageSharedDir, Path: old}})
	<-r.storage.trigger
	r.checkStorages(ctx, true)
	refuse(proto.RPCStorageRemovalVerify)
	if err := os.Rename(filepath.Join(old, "weights"), filepath.Join(base, "quarantine")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.OnRPC(ctx, proto.RPCStorageRemovalVerify, mustRaw(t, p)); err != nil {
		t.Fatal(err)
	}
}

func TestRetiredRemovalVerifiesLegacyWriterJournal(t *testing.T) {
	r := newStorageTestRuntime(t)
	root := t.TempDir()
	r.applyStorages([]proto.StorageTask{{ID: 2, Name: "shared", Type: proto.StorageSharedDir, Path: root}})
	<-r.storage.trigger
	ctx := context.Background()
	r.checkStorages(ctx, true)
	p := proto.ConfirmedStorageRemoveParams{StorageRemoveParams: proto.StorageRemoveParams{StorageID: 2, RelPath: "weights"}, LegacyTarget: "/old-node/share/weights", Mount: proto.StorageRemovalMount(proto.StorageSharedDir, "/old-node/share", "", false), RemovalID: "original-operation"}
	verify := func() error { _, err := r.OnRPC(ctx, proto.RPCStorageRemovalVerify, mustRaw(t, p)); return err }
	if err := verify(); err == nil {
		t.Fatal("missing journal accepted")
	}
	staged := filepath.Join(root, cacheEvictionReceipt(p.LegacyTarget, p.RemovalID), "data")
	writeModel(t, staged, "detached")
	if err := verify(); err == nil {
		t.Fatal("detached data accepted")
	}
	if err := os.Rename(staged, filepath.Join(root, "quarantined")); err != nil {
		t.Fatal(err)
	}
	if err := verify(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "quarantined", "model.safetensors")); err != nil || string(b) != "detached" {
		t.Fatalf("quarantined bytes: %q %v", b, err)
	}
}

func TestLegacySharedRemovalRejectsLocalReceiptOnReplacement(t *testing.T) {
	r := newStorageTestRuntime(t)
	ctx := context.Background()
	base := t.TempDir()
	path, old := filepath.Join(base, "share"), filepath.Join(base, "old")
	p := proto.ConfirmedStorageRemoveParams{
		StorageRemoveParams: proto.StorageRemoveParams{StorageID: 2, RelPath: "weights"},
		Mount:               proto.StorageRemovalMount(proto.StorageSharedDir, path, "", false),
		RemovalID:           "legacy-before-replacement",
	}
	journal := cacheEvictionReceipt(filepath.Join(path, p.RelPath), p.RemovalID)
	writeModel(t, filepath.Join(path, journal, "data"), "old weights")
	receipt := filepath.Join(r.storage.stateDir, journal)
	if err := os.MkdirAll(filepath.Dir(receipt), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(receipt, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0755); err != nil {
		t.Fatal(err)
	}
	r.applyStorages([]proto.StorageTask{{ID: 2, Name: "shared", Type: proto.StorageSharedDir, Path: path}})
	<-r.storage.trigger
	r.checkStorages(ctx, true)
	if _, err := r.OnRPC(ctx, proto.RPCStorageRemoveConfirmed, mustRaw(t, p)); !errors.Is(err, &proto.RPCError{Code: proto.ErrorModelFileChanged}) {
		t.Fatalf("replacement acknowledged the legacy operation: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(old, journal, "data", "model.safetensors")); err != nil || string(data) != "old weights" {
		t.Fatalf("old bytes %q: %v", data, err)
	}
}
