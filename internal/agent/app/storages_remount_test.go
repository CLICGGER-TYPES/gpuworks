package app

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/storagemount"
	"gpuworks.ai/gpuworks/internal/proto"
)

func remountingCode(t *testing.T, err error) string {
	t.Helper()
	var coded *proto.RPCError
	if !errors.As(err, &coded) {
		t.Fatalf("%v is not a coded RPC error", err)
	}
	return coded.Code
}

// A user that comes while a remount holds the mount point waits for it and
// then passes; one that waits longer than a remount may take fails as
// remounting (ADR 0116 decision 5).
func TestAUserAtAClosedMountPointWaitsForTheRemount(t *testing.T) {
	var g mountGates
	open, ok := g.close("/mnt/share", time.Second)
	if !ok {
		t.Fatal("closing a mount point nobody passes failed")
	}
	passed := make(chan error, 1)
	go func() {
		leave, err := g.pass(context.Background(), "/mnt/share", 5*time.Second)
		if err == nil {
			leave()
		}
		passed <- err
	}()
	select {
	case err := <-passed:
		t.Fatalf("passed a closed mount point: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if leave, err := g.pass(context.Background(), "/mnt/other", 0); err != nil {
		t.Fatalf("another mount point is closed too: %v", err)
	} else {
		leave()
	}
	open()
	if err := <-passed; err != nil {
		t.Fatalf("after the remount: %v", err)
	}

	open, _ = g.close("/mnt/share", time.Second)
	defer open()
	_, err := g.pass(context.Background(), "/mnt/share", 20*time.Millisecond)
	if remountingCode(t, err) != proto.ErrorStorageRemounting {
		t.Fatalf("waited too long: %v", err)
	}
}

// A remount waits for the users passing the gate to register; one still
// passing after a mount timeout leaves the mount point open again.
func TestARemountWaitsForTheUsersPassingTheGate(t *testing.T) {
	var g mountGates
	leave, err := g.pass(context.Background(), "/mnt/share", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := g.close("/mnt/share", 20*time.Millisecond); ok {
		t.Fatal("the remount closed a mount point a user was passing")
	}
	if again, err := g.pass(context.Background(), "/mnt/share", 0); err != nil {
		t.Fatalf("a refused remount left the mount point closed: %v", err)
	} else {
		again()
	}
	closed := make(chan func(), 1)
	go func() {
		open, ok := g.close("/mnt/share", 5*time.Second)
		if !ok {
			open = nil
		}
		closed <- open
	}()
	time.Sleep(20 * time.Millisecond)
	leave()
	leave() // leaving twice does not let another user out
	open := <-closed
	if open == nil {
		t.Fatal("the remount did not get the mount point once the user left")
	}
	open()
	if len(g.points) != 0 {
		t.Fatalf("open gates nobody passes are kept: %v", g.points)
	}
}

// remountNode is a node with one agent-made NFS storage, ready, at root.
func remountNode(t *testing.T) (*NodeRuntime, string) {
	t.Helper()
	n := newNodeRuntime(slog.New(slog.DiscardHandler), nil, filepath.Join(t.TempDir(), "models"), "none", metricsOnlyProber{}, nil)
	root := filepath.Join(t.TempDir(), "nfs")
	n.storage.mu.Lock()
	n.storage.tasks[7] = proto.StorageTask{ID: 7, Name: "share", Type: proto.StorageNFS, Path: root, Export: "nas:/m"}
	n.storage.statuses[7] = storagemount.Status{ID: 7, Path: root, State: storagemount.StateReady, Writable: true}
	n.storage.mu.Unlock()
	return n, root
}

// The remount's hold refuses a mount point something registered under, and
// opens it again; with nothing there it keeps it closed until released.
func TestARemountHoldsOnlyAMountPointNothingUses(t *testing.T) {
	n, root := remountNode(t)
	n.modelWork().dlMu.Lock()
	n.modelWork().downloading["k"] = &modelDownload{target: filepath.Join(root, "org", "m")}
	n.modelWork().dlMu.Unlock()
	if _, err := n.storage.holdForRemount(root); remountingCode(t, err) != proto.ErrorStorageRemountInUse {
		t.Fatalf("a download in flight: %v", err)
	}
	if leave, err := n.storage.enter(context.Background(), filepath.Join(root, "x"), 0); err != nil {
		t.Fatalf("a refused remount left the mount point closed: %v", err)
	} else {
		leave()
	}
	n.modelWork().dlMu.Lock()
	delete(n.modelWork().downloading, "k")
	n.modelWork().dlMu.Unlock()
	release, err := n.storage.holdForRemount(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.storage.enter(context.Background(), filepath.Join(root, "x"), 0); remountingCode(t, err) != proto.ErrorStorageRemounting {
		t.Fatalf("a user passed a held mount point: %v", err)
	}
	// A path on no remountable storage is not held up.
	if leave, err := n.storage.enter(context.Background(), n.ModelsRoot(), 0); err != nil {
		t.Fatal(err)
	} else {
		leave()
	}
	release()
}

// A transfer into a storage that is being remounted waits at most the
// remount's limit, then fails as remounting without registering.
func TestAReceiveIntoARemountingStorageFailsAsRemounting(t *testing.T) {
	n, root := remountNode(t)
	saved := remountWait
	remountWait = 20 * time.Millisecond
	t.Cleanup(func() { remountWait = saved })
	release, err := n.storage.holdForRemount(root)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_, err = n.modelWork().rpcModelSyncListen(context.Background(), mustRaw(t, proto.ModelSyncListenParams{
		TransferID: "t", Key: "k", StorageID: 7, TargetPath: "org/m", Token: "secret",
	}))
	if remountingCode(t, err) != proto.ErrorStorageRemounting {
		t.Fatalf("receive: %v", err)
	}
	n.modelWork().syncMu.Lock()
	defer n.modelWork().syncMu.Unlock()
	if len(n.modelWork().modelSyncs) != 0 {
		t.Fatalf("a refused receive registered: %+v", n.modelWork().modelSyncs)
	}
}

// A download into a storage that is being remounted does not hold up the
// state sync: it waits parked, and the storage check retries it.
func TestADownloadIntoARemountingStorageParks(t *testing.T) {
	n, root := remountNode(t)
	release, err := n.storage.holdForRemount(root)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	task := proto.ModelFileTask{Key: "k", DesiredState: "present", StorageID: 7, RelPath: "org/m",
		Acquisition: proto.ModelAcquireDownload, Source: "huggingface", SourceID: "org/m"}
	done := make(chan struct{})
	go func() {
		n.modelWork().reconcileModelFileTask(context.Background(), task, false)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the download waited for the remount")
	}
	if _, parked := n.storageWork().parked("k"); !parked {
		t.Fatal("the download was not parked")
	}
	n.modelWork().dlMu.Lock()
	defer n.modelWork().dlMu.Unlock()
	if len(n.modelWork().downloading) != 0 {
		t.Fatalf("a download started under a held mount point: %+v", n.modelWork().downloading)
	}
}
