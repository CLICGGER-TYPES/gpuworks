package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/engine"
	"gpuworks.ai/gpuworks/internal/agent/storagemount"
	"gpuworks.ai/gpuworks/internal/proto"
)

// nfsHost stands in for the node's mount and umount commands and the mount
// table they change: a mount is an NFS entry in mountinfo and statfs says NFS
// under it, until umount takes it off. onMount runs before each mount, with
// how many mounts ran so far, outside the host's lock; output it returns
// fails that mount as mount.nfs would.
type nfsHost struct {
	t        *testing.T
	mu       sync.Mutex
	infoPath string
	mounts   map[string]string // mount point -> options
	exports  map[string]string // mount point -> export
	count    int
	onMount  func(n int) string
}

func newNFSHost(t *testing.T) *nfsHost {
	h := &nfsHost{t: t, infoPath: filepath.Join(t.TempDir(), "mountinfo"), mounts: map[string]string{}, exports: map[string]string{}}
	h.writeLocked()
	return h
}

func (h *nfsHost) writeLocked() {
	lines := []string{"22 1 8:1 / / rw - ext4 /dev/sda1 rw"}
	paths := make([]string, 0, len(h.mounts))
	for path := range h.mounts {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for i, path := range paths {
		lines = append(lines, fmt.Sprintf("%d 22 0:%d / %s rw,relatime shared:%d - nfs4 %s rw,vers=4.2", 100+i, 50+i, path, 200+i, h.exports[path]))
	}
	if err := os.WriteFile(h.infoPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *nfsHost) run(_ context.Context, name string, args ...string) ([]byte, error) {
	switch {
	case name == "mount" && len(args) == 6 && args[0] == "-t" && args[1] == "nfs" && args[2] == "-o":
		h.mu.Lock()
		h.count++
		n, hook := h.count, h.onMount
		h.mu.Unlock()
		if hook != nil {
			if out := hook(n); out != "" {
				return []byte(out + "\n"), errors.New("exit status 32")
			}
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if _, stacked := h.mounts[args[5]]; stacked {
			h.t.Errorf("a second mount was stacked on %s", args[5])
		}
		h.mounts[args[5]], h.exports[args[5]] = args[3], args[4]
		h.writeLocked()
		return nil, nil
	case name == "umount" && len(args) == 1:
		h.mu.Lock()
		defer h.mu.Unlock()
		if _, ok := h.mounts[args[0]]; !ok {
			return []byte("umount: " + args[0] + ": not mounted.\n"), errors.New("exit status 32")
		}
		delete(h.mounts, args[0])
		delete(h.exports, args[0])
		h.writeLocked()
		return nil, nil
	}
	return []byte(name + ": unexpected call\n"), errors.New("exit status 1")
}

func (h *nfsHost) statfs(path string) (storagemount.Usage, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	magic := uint64(0xEF53) // ext4
	for dir := filepath.Clean(path); ; dir = filepath.Dir(dir) {
		if _, ok := h.mounts[dir]; ok {
			magic = 0x6969 // NFS_SUPER_MAGIC
			break
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	return storagemount.Usage{TotalBytes: 100 << 30, AvailableBytes: 40 << 30, FSType: magic}, nil
}

func (h *nfsHost) options(path string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.mounts[path]
}

// remountFlow is a node with one NFS storage the agent mounted with the
// default options, whose options have since changed to vers=4.1.
type remountFlow struct {
	*storageTestRuntime
	host  *nfsHost
	share proto.StorageTask
}

func newRemountFlow(t *testing.T) *remountFlow {
	t.Helper()
	r := newStorageTestRuntime(t)
	host := newNFSHost(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	r.storage.manager = storagemount.New(storagemount.Options{
		Runner: host.run, MountinfoPath: host.infoPath, Statfs: host.statfs, IsRoot: func() bool { return true },
		MountTimeout: 5 * time.Second, ProbeDir: filepath.Join(t.TempDir(), "probe"), Logger: log,
		Busy: mountBusy(func() *engine.Engine { return r.engine }), InUse: r.storage.inUse,
	})
	root := filepath.Join(t.TempDir(), "share")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	f := &remountFlow{storageTestRuntime: r, host: host, share: proto.StorageTask{ID: 7, Name: "share", Type: proto.StorageNFS, Path: root, Export: "nas:/models"}}
	r.applyStorages([]proto.StorageTask{f.share})
	<-r.storage.trigger
	r.checkStorages(context.Background(), true)
	if got := host.options(root); got != "rw,noatime" {
		t.Fatalf("first mount with %q", got)
	}
	f.share.MountOptions = "vers=4.1"
	r.applyStorages([]proto.StorageTask{f.share})
	<-r.storage.trigger
	return f
}

// remountHeldAt starts a remount and returns once it is inside mount number
// n, holding the mount point closed; the mount goes on, failing with fail
// when it is set, once the returned function is called. done carries the
// remount's answer.
func (f *remountFlow) remountHeldAt(t *testing.T, n int, fail string) (release func(), done <-chan error) {
	t.Helper()
	inside, held := make(chan struct{}), make(chan struct{})
	f.host.onMount = func(count int) string {
		if count != n {
			return ""
		}
		close(inside)
		<-held
		return fail
	}
	result := make(chan error, 1)
	go func() {
		_, err := f.storage.rpcRemount(context.Background(), mustRaw(t, proto.StorageRemountParams{StorageID: f.share.ID}))
		result <- err
	}()
	select {
	case <-inside:
	case <-time.After(10 * time.Second):
		t.Fatal("the remount never reached the mount")
	}
	return func() { close(held) }, result
}

// copyArrivesDuringTheRemount sends a copy into the storage while the remount
// holds it and checks that the state update does not wait for the remount,
// that another update goes through meanwhile, and that the copy waits parked
// with the code that says why.
func (f *remountFlow) copyArrivesDuringTheRemount(t *testing.T) proto.ModelFileTask {
	t.Helper()
	source := filepath.Join(t.TempDir(), "source")
	writeModel(t, source, "weights")
	task := modelWriterTask("copy-1", "org/model", proto.ModelAcquireCopy, source, "")
	task.StorageID = f.share.ID
	other := parkedTask("other", 0, "org/other")
	updated := make(chan struct{})
	go func() {
		f.OnStateUpdate(context.Background(), proto.StateUpdate{ModelFiles: []proto.ModelFileTask{task}})
		f.OnStateUpdate(context.Background(), proto.StateUpdate{ModelFiles: []proto.ModelFileTask{other}})
		close(updated)
	}()
	select {
	case <-updated:
	case <-time.After(5 * time.Second):
		t.Fatal("the state update waited for the remount")
	}
	if st := f.lastFile(t, other.Key); st.State == "" {
		t.Fatalf("the other update was not applied: %+v", st)
	}
	if st := f.lastFile(t, task.Key); st.State != proto.MFPending || st.TransferErrorCode != proto.ErrorStorageRemounting || st.TransferID != task.TransferID {
		t.Fatalf("the parked copy reports %+v, want pending with %s", st, proto.ErrorStorageRemounting)
	}
	if _, parked := f.storageWork().parked(task.Key); !parked {
		t.Fatal("the copy is not parked")
	}
	f.modelWork().dlMu.Lock()
	defer f.modelWork().dlMu.Unlock()
	if len(f.modelWork().downloading) != 0 {
		t.Fatalf("a copy started under the remount: %+v", f.modelWork().downloading)
	}
	return task
}

// resume runs the storage check the remount asked for, as the background
// loop would, and waits for the copy to finish.
func (f *remountFlow) resume(t *testing.T, task proto.ModelFileTask) {
	t.Helper()
	select {
	case <-f.storage.trigger:
	case <-time.After(5 * time.Second):
		t.Fatal("the remount did not ask for a storage check")
	}
	f.checkStorages(context.Background(), true)
	st := f.waitFile(t, task.Key, proto.MFPresent, proto.MFFailed)
	if st.State != proto.MFPresent || st.TransferErrorCode != "" {
		t.Fatalf("the copy after the remount: %+v", st)
	}
	if _, err := os.Stat(filepath.Join(f.share.Path, "org", "model", "config.json")); err != nil {
		t.Fatalf("the copy is not on the storage: %v", err)
	}
}

// A copy that comes while the storage is being remounted waits parked,
// without holding up the state sync, and runs on the new mount once the
// remount asks for a storage check (ADR 0116 decision 5).
func TestACopyDuringARemountParksAndRunsOnTheNewMount(t *testing.T) {
	f := newRemountFlow(t)
	// Mount 1 was the first mount, 2 the trial: 3 is the new mount, with
	// the old one already off.
	release, done := f.remountHeldAt(t, 3, "")
	task := f.copyArrivesDuringTheRemount(t)
	release()
	if err := <-done; err != nil {
		t.Fatalf("remount: %v", err)
	}
	if got := f.host.options(f.share.Path); got != "rw,vers=4.1,noatime" {
		t.Fatalf("mounted with %q after the remount", got)
	}
	f.resume(t, task)
	if got := f.host.options(f.share.Path); got != "rw,vers=4.1,noatime" {
		t.Fatalf("the copy ran on a mount with %q", got)
	}
}

// A remount that fails leaves the old mount, and the copy that waited for it
// runs there.
func TestACopyParkedByAFailedRemountRunsOnTheOldMount(t *testing.T) {
	f := newRemountFlow(t)
	release, done := f.remountHeldAt(t, 2, "mount.nfs: Protocol not supported") // the trial mount
	task := f.copyArrivesDuringTheRemount(t)
	release()
	if err := <-done; remountingCode(t, err) != proto.ErrorStorageRemountProbeFailed {
		t.Fatalf("remount: %v", err)
	}
	f.resume(t, task)
	if got := f.host.options(f.share.Path); got != "rw,noatime" {
		t.Fatalf("the copy ran on a mount with %q, want the old one", got)
	}
}
