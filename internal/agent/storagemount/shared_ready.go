package storagemount

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
)

// Keep the observed mount alive through validation and the write probe.
// The final observation invalidates readiness if the pathname was redirected.
func (m *Manager) finishSharedReady(ctx context.Context, sp Spec, st Status) Status {
	probeCtx, cancel := context.WithTimeout(ctx, m.o.CallTimeout)
	defer cancel()
	var ready Status
	err := m.call(ctx, storageKey(sp.ID), func() error {
		var err error
		ready, err = m.observeSharedMount(probeCtx, sp, st)
		return err
	})
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			err = ErrUnresponsive
		}
		return failErr(st, err, "statfs")
	}
	return ready
}

func (m *Manager) observeSharedMount(ctx context.Context, sp Spec, st Status) (Status, error) {
	root, err := os.OpenRoot(sp.Path)
	if err != nil {
		return st, err
	}
	defer root.Close()
	identity, err := openedMountIdentity(root)
	if err != nil {
		return st, err
	}
	u, err := m.statShared(root, sp.Path)
	if err != nil {
		return st, err
	}

	entries, readErr := m.readMounts()
	entry, found := FindMount(entries, sp.Path)
	if sp.Type != TypeSharedDir {
		if readErr != nil {
			return failWith(st, ReasonOther, "cannot read mountinfo: "+readErr.Error()), nil
		}
		if !found {
			return failWith(st, ReasonNotMounted, fmt.Sprintf("no NFS mount at %s", sp.Path)), nil
		}
		if !strings.HasPrefix(entry.FSType, "nfs") {
			return failWith(st, ReasonNotMounted, fmt.Sprintf("%s is mounted as %s from %s, not as NFS", sp.Path, entry.FSType, entry.Source)), nil
		}
		if !sp.Existing {
			if reason, message := heldByAnother(entry, sp); reason != "" {
				return failWith(st, reason, message), nil
			}
		}
	} else if !found && !IsNetworkFS(u.FSType) {
		return failWith(st, ReasonNotMounted, fmt.Sprintf("%s is neither a mount point nor on a network filesystem", sp.Path)), nil
	}
	if runtime.GOOS == "linux" && m.o.MountinfoPath == "/proc/self/mountinfo" {
		// The mount table can change independently of the root descriptor.
		// Resolve the observed source by matching the descriptor's mount ID.
		if !found {
			entry, found = ContainingMount(entries, sp.Path)
		}
		if !found || entry.ID != linuxMountID(identity) {
			return changedSharedMount(st), nil
		}
	}
	// A hard mount can return from statfs after the caller timed out or
	// forced it off. In that case no write probe should follow.
	if err := ctx.Err(); err != nil {
		return st, err
	}
	writable := probeSharedMount(ctx, root, identity)
	current, err := os.OpenRoot(sp.Path)
	if err != nil {
		return st, err
	}
	defer current.Close()
	currentIdentity, err := openedMountIdentity(current)
	if err != nil {
		return st, err
	}
	if currentIdentity != identity {
		return changedSharedMount(st), nil
	}

	st.State, st.Reason, st.Message = StateReady, "", ""
	st.TotalBytes, st.AvailableBytes, st.fsMagic = u.TotalBytes, u.AvailableBytes, u.FSType
	st.Writable = writable
	st.MountIdentity = removalIdentity(proto.StorageRemovalMount(sp.Type, sp.Path, sp.Export, sp.Existing), identity)
	return st, nil
}

func changedSharedMount(st Status) Status {
	return failWith(st, ReasonOther, "the shared mount changed during observation")
}

func linuxMountID(identity string) string {
	return identity[strings.LastIndexByte(identity, ':')+1:]
}

func probeSharedMount(ctx context.Context, root *os.Root, identity string) bool {
	if err := root.MkdirAll(MetaDirName, 0o755); err != nil {
		return false
	}
	dir, err := root.OpenRoot(MetaDirName)
	if err != nil {
		return false
	}
	defer dir.Close()
	if runtime.GOOS == "linux" {
		meta, err := openedMountIdentity(dir)
		if err != nil || linuxMountID(meta) != linuxMountID(identity) {
			return false
		}
	}
	if ctx.Err() != nil {
		return false
	}
	name := ".probe-" + rand.Text()
	f, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false
	}
	return errors.Join(f.Close(), dir.Remove(name)) == nil
}

func statOpenedShare(root *os.Root, path string) (Usage, error) {
	if runtime.GOOS != "linux" {
		return defaultStatfs(path)
	}
	f, err := root.Open(".")
	if err != nil {
		return Usage{}, err
	}
	defer f.Close()
	return defaultStatfs(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
}
