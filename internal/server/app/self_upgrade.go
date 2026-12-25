package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/datafloor"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/selfinstall"
	"gpuworks.ai/gpuworks/internal/version"
)

// Self-upgrade from the console (ADR 0040). The server swaps its own binary
// and restarts through the service manager, so it only offers this when that
// manager exists and the binary it runs is the installation's, in a tree it
// can write.

// installLayout is the installation this process runs from, or the reason a
// console upgrade is not possible: no_service_manager, not_installed,
// not_installed_binary, cluster_member, shared_root or not_writable. A
// cluster member is refused because swapping one member's server leaves its
// database process and the other members on another release. An install in
// the agent's shared root is refused before the write probe: that root is
// root's (selfinstall.Layout.InSharedRoot), whether or not an older installer
// left it writable, so the page offers the sudo command there instead of
// reporting a permission to grant.
func (s *serverSettings) installLayout() (selfinstall.Layout, string) {
	if s.restart == nil {
		return selfinstall.Layout{}, "no_service_manager"
	}
	layout, reason := selfinstall.LayoutOfRunning(s.cfg.ConfigPath, s.cfg.DataDir, s.executable())
	if reason != "" {
		return selfinstall.Layout{}, reason
	}
	if member, err := selfinstall.ClusterMember(layout.DataDir); err != nil || member {
		return selfinstall.Layout{}, "cluster_member"
	}
	if s.inSharedRoot(layout) {
		return selfinstall.Layout{}, "shared_root"
	}
	probe, err := os.CreateTemp(layout.Dir, ".write-probe-*")
	if err != nil {
		return selfinstall.Layout{}, "not_writable"
	}
	_ = probe.Close()
	_ = os.Remove(probe.Name())
	return layout, ""
}

func (s *serverSettings) executable() string {
	if s.executablePath != "" {
		return s.executablePath
	}
	path, err := os.Executable()
	if err != nil {
		return ""
	}
	return path
}

func (s *serverSettings) InstallDir() string {
	if s.cfg.ConfigPath == "" {
		return ""
	}
	return selfinstall.DirOfConfig(s.cfg.ConfigPath)
}

func (s *serverSettings) SelfUpgradeBlocker() string {
	// A member is upgraded with the cluster's ordered upgrade, never by
	// itself; an automatic check on a cluster only reports (ADR 0120
	// decision 6.2).
	if s.clusterMember {
		return "cluster_member"
	}
	_, blocker := s.installLayout()
	return blocker
}

func (s *serverSettings) RollbackResult(attempt, backup string) (dto.ServerUpgradeProgress, error) {
	unknown := dto.ServerUpgradeProgress{Phase: "unknown"}
	layout, blocker := selfinstall.LayoutOfRunning(s.cfg.ConfigPath, s.cfg.DataDir, s.executable())
	if blocker != "" || (attempt == "" && backup == "") {
		return unknown, nil
	}
	entries, err := selfinstall.ReadHistory(layout.HistoryPath())
	if errors.Is(err, os.ErrNotExist) {
		return unknown, nil
	}
	if err != nil {
		return unknown, err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.Action != selfinstall.ActionUpgrade || !(attempt != "" && e.Attempt == attempt || backup != "" && e.Backup == backup) {
			continue
		}
		if e.ConfirmedRollback() && e.PreviousReleaseID == version.Version {
			return dto.ServerUpgradeProgress{Attempt: e.Attempt, Phase: "rollback", From: e.PreviousReleaseID, To: e.ReleaseID}, nil
		}
		break
	}
	return unknown, nil
}

// ReleaseRefusedByData refuses a switch to release (built at builtAt) when the
// live database is too new for it (datafloor.CheckRelease, ADR 0094 decision
// 7.4): the console's upgrade and its list of releases both ask it. Markers
// that cannot be read refuse a release below datafloor.ReleaseFloor.
func (s *serverSettings) ReleaseRefusedByData(release, builtAt string) error {
	target := datafloor.Release{ID: release, BuiltAt: builtAt}
	if s.markers == nil || !datafloor.BelowReleaseFloor(target) {
		return nil
	}
	markers, err := s.markers()
	if err != nil {
		return fmt.Errorf("read the version markers before switching to %s: %w", release, err)
	}
	return datafloor.CheckRelease(markers, target)
}

// RaiseDataFileTenancy raises this member's data files' tenancy records,
// so a release older than them refuses the files as ReleaseRefusedByData
// refuses it the database (ADR 0136 decision 8.2). Nothing to raise before
// serve has opened them.
func (s *serverSettings) RaiseDataFileTenancy(version int) error {
	if s.dataFileTenancy == nil {
		return nil
	}
	return s.dataFileTenancy(version)
}

func (s *serverSettings) Upgrade(ctx context.Context, archive io.Reader, by string, target dto.ServerUpgradeSelection) (dto.ServerUpgradeStarted, error) {
	layout, blocker := s.installLayout()
	if blocker != "" {
		return dto.ServerUpgradeStarted{}, &api.ServerSettingsError{Code: api.ErrorServerUpgradeUnavailable,
			Fallback: "this server cannot upgrade itself (" + blocker + "); run gpuworks upgrade on its host",
			Params:   map[string]any{"reason": blocker}}
	}
	if s.snapshot == nil && !s.replicated {
		return dto.ServerUpgradeStarted{}, errors.New("no database to snapshot")
	}
	deps := selfinstall.NewDeps(io.Discard)
	deps.ServeArgs = s.cfg.ServeArgs
	installer := selfinstall.New(layout, deps, &selfinstall.IO{Out: io.Discard, Err: io.Discard, Quiet: true})
	db := selfinstall.InServiceDatabase{Snapshot: s.snapshot, Replicated: s.replicated, ReleaseGuard: s.ReleaseRefusedByData}
	up, err := installer.StageSelectedInService(ctx, version.Version, archive, db, strings.TrimSpace(by), target.Version, target.Attempt)
	var archiveErr *selfinstall.ArchiveError
	var tooLarge *http.MaxBytesError
	var editionErr *selfinstall.EditionMismatchError
	var protocolErr *selfinstall.ConsoleProtocolError
	var preflightErr *selfinstall.StartPreflightError
	var tooOld *messages.ProductError
	switch {
	case errors.As(err, &preflightErr):
		return dto.ServerUpgradeStarted{}, &api.ServerSettingsError{Code: messages.ErrorServerUpgradeStartPreflightFailed, Fallback: err.Error(),
			Params: map[string]any{"release": preflightErr.Release, "detail": preflightErr.Detail}}
	case errors.As(err, &tooOld) && tooOld.Code() == messages.ErrorServerReleaseTooOldForData:
		return dto.ServerUpgradeStarted{}, &api.ServerSettingsError{Code: tooOld.Code(), Fallback: tooOld.Error(), Params: tooOld.Params()}
	case errors.As(err, &protocolErr):
		return dto.ServerUpgradeStarted{}, &api.ServerSettingsError{Code: messages.ErrorServerUpgradeConsoleProtocolTooOld, Fallback: err.Error(),
			Params: map[string]any{"release": protocolErr.Release, "required": protocolErr.Required}}
	case errors.As(err, &editionErr):
		return dto.ServerUpgradeStarted{}, &api.ServerSettingsError{Code: messages.ErrorServerEditionMismatch, Fallback: err.Error(),
			Params: map[string]any{"release": editionErr.ReleaseID, "release_edition": editionErr.Release, "edition": editionErr.Installed}}
	case errors.Is(err, selfinstall.ErrAlreadyAtRelease):
		return dto.ServerUpgradeStarted{}, &api.ServerSettingsError{Code: api.ErrorServerAlreadyAtRelease,
			Fallback: "the archive holds " + version.Version + ", which this server already runs", Params: map[string]any{"release": version.Version}}
	case errors.As(err, &archiveErr), errors.As(err, &tooLarge):
		return dto.ServerUpgradeStarted{}, &api.ServerSettingsError{Code: api.ErrorServerUpgradeArchiveInvalid,
			Fallback: "not a gpuworks release archive for this server: " + err.Error(), Params: map[string]any{"detail": err.Error()}}
	case err != nil:
		return dto.ServerUpgradeStarted{}, err
	}
	s.restart()
	return dto.ServerUpgradeStarted{From: up.From, To: up.To, Backup: up.Backup}, nil
}
