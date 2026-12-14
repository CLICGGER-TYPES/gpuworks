package selfinstall

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/securefile"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/pkg/pathtrust"
)

// writeFileAtomic replaces path in one step: readers either see the old file or
// the new one, never a half-written one, and a power loss never leaves path
// empty (publishTemp). The temporary file is created next to the target so
// the rename stays within one filesystem.
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	return publishTemp(tmp, path)
}

// publishTemp puts the written temporary file tmp, in path's directory, at
// path, so that it survives a power loss: its content reaches the disk before
// the rename, and the rename before publishTemp returns. Without the first
// sync a filesystem may persist the rename before the data, which leaves an
// empty file under the new name; without the second the rename itself may be
// lost. tmp is closed either way; removing it on failure is the caller's.
func publishTemp(tmp *os.File, path string) error {
	if err := syncFile(tmp); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// syncFile flushes f, a file or a directory, to the disk. It is a test seam:
// tests wrap it to see the order of what is synced and to make a sync fail.
var syncFile = (*os.File).Sync

// The tree is handed to the service group at the end of an install, so the
// first install into a fresh /opt happens while the operator cannot write
// there yet. The fallback stages privately before publishing with a rename;
// an operator without sudo gets the original direct-write error.

// canSudo reports whether a failed direct write has anywhere to fall back to.
func (i *Installer) canSudo() bool {
	return i.deps.Euid() == 0 || i.deps.hasSudo()
}

// writeInstalled stores content at path, falling back to a private sudo stage.
func (i *Installer) writeInstalled(ctx context.Context, path string, content []byte, mode os.FileMode) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := writeFileAtomic(path, content, mode); err == nil {
		return nil
	} else if !i.canSudo() {
		return err
	}
	return i.writePrivileged(ctx, path, bytes.NewReader(content), int64(len(content)), mode)
}

// copyInstalled copies src to dst, falling back to a sudo-staged rename. A
// direct `sudo cp` would die on ETXTBSY whenever the running service keeps
// the target mapped; staging a temporary file and renaming it over the target
// is exactly what copyFileAtomic does when it can write.
func (i *Installer) copyInstalled(ctx context.Context, src, dst string, mode os.FileMode) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := copyFileAtomic(src, dst, mode); err == nil {
		return nil
	} else if !i.canSudo() {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	return i.writePrivileged(ctx, dst, in, info.Size(), mode)
}

const privilegedStagePrefix = ".gpuworks-write."

// Positional parameters are paths, mode and expected size; all content stays
// on stdin. The empty file is private before cat starts, even with umask022.
// A short/failed input must never replace the old destination. As in
// publishTemp, the content reaches the disk before it is published and the
// publication before the script returns. `sync FILE` flushes just that file
// or directory with coreutils 8.24 and later; a sync that takes no file
// argument (an older coreutils) ignores it and flushes everything, which is
// as durable. A sync that fails fails the write. Both paths are a plain name
// or absolute, so neither needs `--`.
const privilegedStageContentScript = `set -eu
umask 077
cd "$1"
trap 'rm -f -- content' EXIT
trap 'exit 1' HUP INT TERM
if [ -d "$2" ] && [ ! -L "$2" ]; then exit 1; fi
set -C
: > content
set +C
chmod 0600 content
cat > content
actual=$(wc -c < content)
[ "$actual" -eq "$4" ]
chmod "$3" content
sync content
`
const privilegedWriteScript = privilegedStageContentScript + `mv "$5" -- content "$2"
sync "$(dirname "$2")"
echo ` + privilegedScriptDone + `
`

// privilegedScriptDone is the line the privileged scripts print at their end.
// A sudo that does not run a script as given (one that empties arguments
// containing a single quote runs an empty script) exits 0 without it, so
// runConfirmed requires the line, not only the exit status.
const privilegedScriptDone = "gpuworks-privileged-done"

// ErrPrivilegedStepUnconfirmed is a privileged script that exited 0 without
// its closing line: it did not run as given, and wrote nothing.
var ErrPrivilegedStepUnconfirmed = errors.New("a privileged step exited without confirming its work: its script did not run as given")

// UnconfirmedPrivilegedStep is the failure of the privileged step named step
// that exited 0 without its closing line: the coded form a command ends
// with, wrapping ErrPrivilegedStepUnconfirmed for errors.Is.
func UnconfirmedPrivilegedStep(step string) error {
	return messages.WrapProductError(messages.ErrorPrivilegedStepUnconfirmed,
		fmt.Sprintf("%s: %s", step, ErrPrivilegedStepUnconfirmed),
		map[string]any{"step": step}, ErrPrivilegedStepUnconfirmed)
}

// runConfirmed runs a privileged `sh -c SCRIPT NAME ...` whose script ends by
// printing privilegedScriptDone, and fails when it exits 0 without it.
func (i *Installer) runConfirmed(ctx context.Context, cmd Command) error {
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := i.deps.Run.Run(ctx, cmd); err != nil {
		return err
	}
	if strings.TrimSpace(out.String()) != privilegedScriptDone {
		return UnconfirmedPrivilegedStep(cmd.Args[2])
	}
	return nil
}

// writePrivileged is intentionally limited to a tree writable only by root,
// this operator, or the already authorized platform group. A private stage in
// an untrusted writable parent could itself be renamed/replaced by a symlink.
func (i *Installer) writePrivileged(ctx context.Context, path string, content io.Reader, size int64, mode os.FileMode) error {
	return i.withPrivilegedStage(ctx, path, func(stage, target, rename string) error {
		return i.runConfirmed(ctx, Command{Path: "sh", Args: []string{"-c", privilegedWriteScript, "gpuworks-atomic-write", stage, target, fmt.Sprintf("%04o", mode.Perm()), strconv.FormatInt(size, 10), rename}, Sudo: true, Stdin: content})
	})
}

// withPrivilegedStage protects a single atomic publication, whether its
// content is a regular file or the installer's controlled config alias.
func (i *Installer) withPrivilegedStage(ctx context.Context, path string, publish func(stage, target, rename string) error) (result error) {
	if strings.ContainsAny(path, "\x00\r\n") {
		return errors.New("privileged write path contains a control character")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(absolute))
	if err != nil {
		return fmt.Errorf("inspect privileged write parent; run the whole install or upgrade with sudo: %w", err)
	}
	policy, err := i.sensitiveFilePolicy()
	if err != nil {
		return err
	}
	group := -1
	if gid, trusted := policy.GroupID(); trusted {
		group = gid
	}
	parentInfo, err := trustedWriteParent(parent, group)
	if err != nil {
		return err
	}
	target := filepath.Join(parent, filepath.Base(absolute))
	stage, err := i.deps.Run.Output(ctx, Command{Path: "mktemp", Args: []string{"-d", filepath.Join(parent, privilegedStagePrefix+"XXXXXXXXXX")}, Sudo: true})
	if err != nil {
		return err
	}
	if !filepath.IsAbs(stage) || filepath.Clean(stage) != stage || filepath.Dir(stage) != parent || strings.ContainsAny(stage, "\r\n") || !strings.HasPrefix(filepath.Base(stage), privilegedStagePrefix) {
		return errors.New("privileged writer returned an invalid private staging path")
	}
	suffix := strings.TrimPrefix(filepath.Base(stage), privilegedStagePrefix)
	if len(suffix) != 10 || strings.ContainsFunc(suffix, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z')
	}) {
		return errors.New("privileged writer returned an invalid random staging name")
	}
	stageInfo, err := os.Lstat(stage)
	if err != nil {
		return err
	}
	if !stageInfo.IsDir() || stageInfo.Mode().Perm() != 0o700 || !trustedWriteOwner(stageInfo) {
		return errors.New("privileged staging directory is not private or has an unexpected owner")
	}
	defer func() {
		currentParent, err := trustedWriteParent(parent, group)
		if err != nil || !os.SameFile(parentInfo, currentParent) {
			result = errors.Join(result, errors.New("privileged write parent changed; refusing staging cleanup"), err)
			return
		}
		current, err := os.Lstat(stage)
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		if err != nil || !os.SameFile(stageInfo, current) || !current.IsDir() || current.Mode().Perm() != 0o700 {
			result = errors.Join(result, errors.New("privileged staging identity changed; refusing cleanup"), err)
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := i.deps.Run.Run(cleanup, Command{Path: "rm", Args: []string{"-rf", "--", stage}, Sudo: true}); err != nil {
			result = errors.Join(result, fmt.Errorf("clean private staging directory: %w", err))
		}
	}()
	currentParent, err := trustedWriteParent(parent, group)
	if err != nil || !os.SameFile(parentInfo, currentParent) {
		return errors.Join(errors.New("privileged write parent changed before writing"), err)
	}
	rename := "-fT"
	if runtime.GOOS == "darwin" {
		rename = "-fh"
	}
	return publish(stage, target, rename)
}

// writeTrust is whom the installer trusts with a directory it writes a
// privileged path into: root or the account running it, and group write
// for root's group or group, the service group (-1 for none).
func writeTrust(group int) pathtrust.Trust {
	return pathtrust.Trust{Owners: []int{0, os.Getuid()}, Groups: []int{0, group}}
}

func trustedWriteOwner(info os.FileInfo) bool {
	return writeTrust(-1).Owns(info)
}

func trustedWriteParent(parent string, group int) (os.FileInfo, error) {
	trust := writeTrust(group)
	var first os.FileInfo
	for current := parent; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil {
			return nil, fmt.Errorf("inspect privileged write parent; run the whole install or upgrade with sudo: %w", err)
		}
		if trust.Directory(info, current == parent) != pathtrust.Trusted {
			return nil, fmt.Errorf("untrusted writer can replace privileged path %s; run the whole install or upgrade with sudo", current)
		}
		dir, err := os.Open(current)
		if err != nil {
			return nil, fmt.Errorf("open privileged write parent; run the whole install or upgrade with sudo: %w", err)
		}
		opened, statErr := dir.Stat()
		aclErr := securefile.CheckDirectoryACL(dir)
		closeErr := dir.Close()
		if statErr != nil || !os.SameFile(info, opened) {
			return nil, errors.Join(fmt.Errorf("privileged write parent changed: %s", current), statErr, closeErr)
		}
		if aclErr != nil || closeErr != nil {
			return nil, errors.Join(fmt.Errorf("inspect privileged write directory ACL at %s; repair unexpected ACLs before retrying", current), aclErr, closeErr)
		}
		if first == nil {
			first = info
		}
		if current == filepath.Dir(current) {
			return first, nil
		}
	}
}

// copyFileAtomic copies src to dst through a temporary file, so a failure or a
// power loss never leaves a partial program where the service expects one
// (publishTemp). The copy preserves
// only mode, which is what an installed binary needs.
func copyFileAtomic(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(dst)+".tmp*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	return publishTemp(tmp, dst)
}

// fileExists reports whether path exists as a regular file or directory.
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// mkdirAll creates dir with the given mode, reported with the path for context.
func mkdirAll(dir string, mode os.FileMode) error {
	if err := os.MkdirAll(dir, mode); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	return nil
}
