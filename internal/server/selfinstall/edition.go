package selfinstall

import (
	"context"
	"fmt"
	"io"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/distribution"
)

// EditionCommand is the subcommand a release answers with its edition, on one
// line. A release from before editions does not know it and exits non-zero;
// it counts as the community edition, which is what every such release is.
const EditionCommand = "edition"

// EditionMismatchError is an upgrade that would replace the installation with
// another edition's build. The two editions may keep different data and run
// different install steps, so switching is never a side effect of an upgrade:
// `gpuworks upgrade` asks for --allow-edition-change, and the console refuses
// and points at the new package's own `install --dir` (ADR 0093): an upgrade
// run by the installed binary does not convert.
type EditionMismatchError struct {
	// Installed is the installed binary's edition, Release the new one's.
	Installed string
	Release   string
	ReleaseID string
	// Console marks an in-service upgrade, which has no way to allow it.
	Console bool
}

func (e *EditionMismatchError) Error() string {
	msg := fmt.Sprintf("release %s is the %s edition, but this installation runs the %s edition", e.ReleaseID, e.Release, e.Installed)
	if e.Console {
		return msg + "; to switch editions, unpack this release's package on the server host and run its own `gpuworks install --dir <installation directory>`"
	}
	return msg + "; pass --allow-edition-change to switch editions"
}

// binaryEdition asks a gpuworks binary for its edition. A binary that does
// not know EditionCommand, or answers with something that is not an edition
// name, predates editions and is community. Its complaint about the unknown
// subcommand is not the operator's business, so stderr is discarded.
func (i *Installer) binaryEdition(ctx context.Context, path string) string {
	if err := i.verifyStagedBeforeExec(path); err != nil {
		return distribution.EditionCommunity
	}
	out, err := i.deps.Run.Output(ctx, Command{Path: path, Args: []string{EditionCommand}, Stderr: io.Discard})
	if err != nil {
		return distribution.EditionCommunity
	}
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	line = strings.TrimSpace(line)
	if !distribution.ValidEdition(line) {
		return distribution.EditionCommunity
	}
	return distribution.NormalizeEdition(line)
}

// checkEdition compares the staged binary's edition with the installed one's
// and refuses a change unless allow is set. It runs before the service is
// touched, so a refusal changes nothing. An allowed change is said out loud:
// the release's own install steps belong to its binary, which this run is not.
// When installedUntrusted is true, the existing installed binary failed the
// root-executable trust check and must not be executed as root.
func (i *Installer) checkEdition(ctx context.Context, staged, releaseID string, allow, console, installedUntrusted bool) error {
	if err := i.verifyStagedBeforeExec(staged); err != nil {
		return fmt.Errorf("refusing to inspect staged binary edition: %w", err)
	}
	if installedUntrusted && !console {
		i.io.Warn("warning: skipping edition check for %s because the installed binary failed the root-executable trust check and will not be executed as root", i.layout.Binary())
		return nil
	}
	installed := i.binaryEdition(ctx, i.layout.Binary())
	release := i.binaryEdition(ctx, staged)
	if installed == release {
		return nil
	}
	if !allow || console {
		return &EditionMismatchError{Installed: installed, Release: release, ReleaseID: releaseID, Console: console}
	}
	i.io.Warn("switching this installation from the %s edition to the %s edition (--allow-edition-change)", installed, release)
	i.io.Warn("afterwards run `%s install --dir %s` so the %s edition's own install steps are applied", i.layout.Binary(), i.layout.Dir, release)
	return nil
}
