package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/agent/storagemount"
	"gpuworks.ai/gpuworks/internal/proto"
)

// unmount takes path's mount out of the node's mountinfo, as umount does.
func (f *shareFS) unmount(t *testing.T, path string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mounts = slices.DeleteFunc(f.mounts, func(line string) bool { return strings.Contains(line, " "+path+" ") })
	if err := os.WriteFile(f.infoPath, []byte("22 1 8:1 / / rw - ext4 /dev/sda1 rw\n"+strings.Join(f.mounts, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A write onto a shared storage whose mount dropped after the last check
// (checks run every 30 seconds) does not follow the mount point onto the
// local disk: the task waits, the storage is failed/not_mounted at once,
// and the task runs into the share once it is mounted again (ADR 0034
// decision 1; GWKS-760: weights distributed right after an NFS export
// dropped were written under the bare mount point and reported present).
//
// go test ./internal/agent/app -run TestWriteTaskDoesNotFollowADroppedMountOntoTheLocalDisk
func TestWriteTaskDoesNotFollowADroppedMountOntoTheLocalDisk(t *testing.T) {
	for _, tc := range []struct {
		name    string
		storage func(path string) proto.StorageTask
		// drop leaves path as what a dropped mount leaves behind.
		drop func(r *storageTestRuntime, path string)
	}{
		{"nfs", func(path string) proto.StorageTask {
			return proto.StorageTask{ID: 2, Name: "st1", Type: proto.StorageNFS, Path: path, Export: "nas:/export1", Existing: true}
		}, func(r *storageTestRuntime, path string) { r.fs.unmount(t, path) }},
		{"shared_dir", func(path string) proto.StorageTask {
			return proto.StorageTask{ID: 2, Name: "st1", Type: proto.StorageSharedDir, Path: path}
		}, func(r *storageTestRuntime, path string) { r.fs.unmount(t, path); r.fs.onLocalDisk(path) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newStorageTestRuntime(t)
			shared := t.TempDir()
			r.fs.mountNFS(t, shared)
			r.applyStorages([]proto.StorageTask{tc.storage(shared)})
			<-r.storage.trigger
			r.checkStorages(context.Background(), true)
			if st := r.storage.statuses[2]; st.State != storagemount.StateReady || !st.Writable {
				t.Fatalf("setup: want a ready, writable storage, got %+v", st)
			}

			tc.drop(r, shared)
			source := filepath.Join(t.TempDir(), "source")
			writeModel(t, source, "weights")
			task := proto.ModelFileTask{Key: "f7", StorageID: 2, RelPath: "Qwen/a", DesiredState: "present", Acquisition: proto.ModelAcquireCopy,
				SourcePath: source, Staging: proto.StagingRelPath("cp", "Qwen/a"), Source: "local", SourceID: "Qwen/a"}
			r.modelWork().reconcileModelFile(context.Background(), task)
			if entries := writtenUnder(t, shared); len(entries) != 0 {
				t.Fatalf("written under the dropped mount point: %v", entries)
			}
			if got := r.waitingKeys(); len(got) != 1 || got[0] != "f7" {
				t.Fatalf("the task does not wait for its storage: %v", got)
			}
			if n := r.fileStatusCount("f7"); n != 0 {
				t.Fatalf("the task reported %d statuses, last %+v", n, r.lastFile(t, "f7"))
			}
			if _, _, err := r.storage.readyMount(2); err == nil {
				t.Fatal("readyMount answered the dropped mount point")
			}
			// The write asked for a check, which reports the storage; the task
			// stays parked.
			select {
			case <-r.storage.trigger:
			default:
				t.Fatal("no storage check was asked for")
			}
			r.checkStorages(context.Background(), false)
			if st := r.storage.statuses[2]; st.State != storagemount.StateFailed || st.Reason != storagemount.ReasonNotMounted || st.Writable {
				t.Fatalf("storage after the check = %+v, want failed/not_mounted", st)
			}
			if got := r.waitingKeys(); len(got) != 1 || writtenUnder(t, shared) != nil {
				t.Fatalf("after the check: parked %v, written %v", got, writtenUnder(t, shared))
			}

			// Mounted again: the next check runs the task into the share.
			r.fs.mountNFS(t, shared)
			if tc.name == "shared_dir" {
				r.fs.mu.Lock()
				delete(r.fs.local, filepath.Clean(shared))
				r.fs.mu.Unlock()
			}
			r.checkStorages(context.Background(), true)
			r.waitFile(t, "f7", proto.MFPresent)
			if _, err := os.Stat(filepath.Join(shared, "Qwen", "a")); err != nil {
				t.Fatalf("the model is not in the share once mounted again: %v", err)
			}
		})
	}
}

// A peer transfer onto a shared storage whose mount dropped after the last
// check is refused before the receiver listens: the storage's status still
// says ready, so only the backing check past the gate keeps the transfer off
// the local disk under the bare mount point. It asks for a storage check,
// which reports the storage.
//
// go test ./internal/agent/app -run TestPeerReceiverRefusesADroppedMount
func TestPeerReceiverRefusesADroppedMount(t *testing.T) {
	r := newStorageTestRuntime(t)
	shared := t.TempDir()
	r.fs.mountNFS(t, shared)
	r.applyStorages([]proto.StorageTask{{ID: 2, Name: "st1", Type: proto.StorageNFS, Path: shared, Export: "nas:/export1", Existing: true}})
	<-r.storage.trigger
	r.checkStorages(context.Background(), true)
	if st := r.storage.statuses[2]; st.State != storagemount.StateReady || !st.Writable {
		t.Fatalf("setup: want a ready, writable storage, got %+v", st)
	}

	r.fs.unmount(t, shared)
	_, err := r.modelWork().rpcModelSyncListen(context.Background(), mustRaw(t, proto.ModelSyncListenParams{
		Key: "f7", StorageID: 2, TransferID: "peer-1", TargetPath: "Qwen/a", Token: "secret", BindIP: "127.0.0.1",
		ExpectedFileBytes: 1 << 20,
	}))
	if err == nil || !strings.Contains(err.Error(), "not mounted on this node any more") {
		t.Fatalf("listen err = %v, want the dropped-mount refusal", err)
	}
	if code := refusalCode(t, err); code != proto.ErrorPeerTargetStorageUnavailable {
		t.Fatalf("dropped-mount refusal code = %q, want %s", code, proto.ErrorPeerTargetStorageUnavailable)
	}
	r.modelWork().syncMu.Lock()
	syncs := len(r.modelWork().modelSyncs)
	r.modelWork().syncMu.Unlock()
	if syncs != 0 || r.fileStatusCount("f7") != 0 {
		t.Fatalf("refused listen left %d receivers and %d statuses", syncs, r.fileStatusCount("f7"))
	}
	if entries := writtenUnder(t, shared); len(entries) != 0 {
		t.Fatalf("written under the dropped mount point: %v", entries)
	}
	select {
	case <-r.storage.trigger:
	default:
		t.Fatal("no storage check was asked for")
	}
	r.checkStorages(context.Background(), false)
	if st := r.storage.statuses[2]; st.State != storagemount.StateFailed || st.Reason != storagemount.ReasonNotMounted {
		t.Fatalf("storage after the check = %+v, want failed/not_mounted", st)
	}
}

// A remount takes the mount point down behind its gate, which a copy passes
// before the mount is confirmed: a copy that comes meanwhile parks at the gate
// as remounting, and the storage is not taken for a dropped mount.
//
// go test ./internal/agent/app -run TestARemountIsNotTakenForADroppedMount
func TestARemountIsNotTakenForADroppedMount(t *testing.T) {
	f := newRemountFlow(t)
	// Mount 3 is the new mount, with the old one already off.
	release, done := f.remountHeldAt(t, 3, "")
	task := f.copyArrivesDuringTheRemount(t)
	f.storage.mu.RLock()
	st := f.storage.statuses[f.share.ID]
	f.storage.mu.RUnlock()
	if st.State != storagemount.StateReady {
		t.Fatalf("storage during the remount = %+v, want ready", st)
	}
	release()
	if err := <-done; err != nil {
		t.Fatalf("remount: %v", err)
	}
	f.resume(t, task)
}

// writtenUnder lists what is under dir besides the storage's own metadata
// directory, which the checks write.
func writtenUnder(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if e.Name() != storagemount.MetaDirName {
			names = append(names, e.Name())
		}
	}
	return names
}
