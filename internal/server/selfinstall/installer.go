package selfinstall

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Installer runs install and upgrade for one installation directory. Build it
// with New and use it for a single command: Install and Upgrade adopt the
// layout recorded by an existing installation, so the layout may change while
// the command runs and the type is not safe for concurrent use.
type Installer struct {
	layout Layout
	deps   Deps
	io     *IO
	// self is the executable to install; empty means the running one.
	self string
	// hooks are the build's install steps (see InstallHook).
	hooks []InstallHook
	// stoppedSteps are the build's steps run with the service stopped (see
	// ServiceStoppedStep).
	stoppedSteps []ServiceStoppedStep
	// layoutChanges are the layout migrations this run made, waiting to be
	// recorded in the install history (see recordLayoutChanges).
	layoutChanges []LayoutChange
	// layoutChecks are coded, parameterized check results from inspecting or
	// migrating the root-owned install layout (ADR 0067).
	layoutChecks []LayoutCheckResult
	// sharedRootMigrated says this run moved the shared root to root's
	// ownership, so a later refusal cannot claim nothing was changed.
	sharedRootMigrated bool
	// rootOwnedMigrated says this run moved a dedicated install directory to
	// root's ownership, so a later refusal cannot claim nothing was changed.
	rootOwnedMigrated bool
	// stagePrivate forces command-line upgrades to stage the release in a
	// private 0700 directory inside the root-owned install dir rather than
	// the service-owned tmp/.
	stagePrivate bool
	// systemdSearchPaths are where uninstall looks for the unit's drop-ins
	// (CheckUninstallServiceOverrides); empty is systemd's standard paths.
	systemdSearchPaths []string
	// staging is where a command-line upgrade stages its release (see
	// upgradeStaging); nil until the upgrade first needs it.
	staging *upgradeStaging
	// errorCodes is the build's error-code mapping (WithErrorCodes).
	errorCodes func(error) error
	// stepLogFile is where this run's step commands write their stderr
	// (stepLog); nil until the first one runs.
	stepLogFile *os.File
	// releaseGuard refuses a switch to a release the data in dataDir is too
	// new for (WithReleaseGuard); nil allows every release.
	releaseGuard func(ctx context.Context, dataDir, release, builtAt string) error
}

// WithReleaseGuard makes Upgrade ask guard, with the data directory, the
// target release and the build time its source reports, before it switches the binary, --force or not: a release
// the data is too new for is refused before anything is staged (ADR 0094
// decision 7.4). The build reads the data's version markers in guard; this
// package does not open the database.
func (i *Installer) WithReleaseGuard(guard func(ctx context.Context, dataDir, release, builtAt string) error) *Installer {
	i.releaseGuard = guard
	return i
}

// New builds an installer for a layout.
func New(layout Layout, deps Deps, io *IO) *Installer {
	if io == nil {
		io = &IO{}
	}
	return &Installer{layout: layout, deps: deps, io: io}
}

// WithErrorCodes sets the build's error-code mapping: the errors install,
// upgrade and the start guard write into the install history go through it,
// so the history carries the build's product code. It only adds a code (see
// cli.Options.ErrorCodes); nil, the community build's, writes them as they
// are.
func (i *Installer) WithErrorCodes(codes func(error) error) *Installer {
	i.errorCodes = codes
	return i
}

// ErrorCodes is the build's error-code mapping (WithErrorCodes).
func (i *Installer) ErrorCodes() func(error) error { return i.errorCodes }

// coded is err with the build's product code, as the history records it.
func (i *Installer) coded(err error) error {
	return codedWith(i.errorCodes, err)
}

// codedWith applies codes to err; an error it does not know, or no mapping,
// leaves err as it is.
func codedWith(codes func(error) error, err error) error {
	if err == nil || codes == nil {
		return err
	}
	if mapped := codes(err); mapped != nil {
		return mapped
	}
	return err
}

// historyText is the text the install history records for err: with the
// build's product code in front when codes gives one, err's own text when
// there is no mapping.
func historyText(codes func(error) error, err error) string {
	if codes == nil {
		return err.Error()
	}
	mapped := codedWith(codes, err)
	var product *messages.ProductError
	if errors.As(mapped, &product) && product.Code() != "" {
		return product.Code() + ": " + mapped.Error()
	}
	return mapped.Error()
}

// WithSelf overrides the executable install copies. Tests point it at a fixture
// binary instead of the test binary itself.
func (i *Installer) WithSelf(path string) *Installer {
	i.self = path
	return i
}

// WithSystemdSearchPaths overrides the directories uninstall looks for the
// unit's drop-ins in, besides the unit's own directory. Tests point them at
// temporary directories instead of the host's /etc, /run and /usr/lib.
func (i *Installer) WithSystemdSearchPaths(dirs ...string) *Installer {
	i.systemdSearchPaths = append([]string(nil), dirs...)
	return i
}

// selfPath resolves the binary install copies into place.
func (i *Installer) selfPath() (string, error) {
	if strings.TrimSpace(i.self) != "" {
		return i.self, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return exe, nil
}

// unitConfig renders what the service definition needs.
func (i *Installer) unitConfig(serviceUser, mode string) UnitConfig {
	cfg := UnitConfig{
		Binary:      i.layout.Binary(),
		ConfigPath:  i.layout.ConfigPath(),
		DataDir:     i.layout.DataDir,
		ServiceUser: serviceUser,
	}
	cfg.StderrLog = i.layout.StderrLog()
	if mode == ModeSystemd && serviceUser != "" && serviceUser != "root" {
		cfg.ServiceGroup = DefaultCredentialGroup
	}
	if mode == ModeSystemd {
		cfg.SupplementaryGroups = i.supplementaryGroups()
	}
	if mode == ModeNohup {
		// The detached process runs as whoever starts it.
		cfg.ServiceUser = ""
	}
	return cfg
}

// service builds the supervisor handle for a mode.
func (i *Installer) service(mode, serviceUser string, cfg UnitConfig) Service {
	return Service{
		Layout: i.layout,
		Mode:   mode,
		Cfg:    cfg,
		Deps:   i.deps,
		IO:     i.io,
	}
}

// serviceActive reports whether the installed service is currently running. It
// checks every supervision mode, because preflight must recognise an
// installation left behind by an earlier run with different flags, and is used
// to tell "the port is ours" from "the port belongs to something else".
func (i *Installer) serviceActive(ctx context.Context) bool {
	for _, mode := range []string{ModeSystemd, ModeLaunchd, ModeNohup} {
		if mode == ModeSystemd && !i.deps.systemdRunning() {
			// Only a running systemd can be asked (a Mac has no systemctl).
			continue
		}
		if i.service(mode, "", i.unitConfig("", mode)).Active(ctx) {
			return true
		}
	}
	return false
}
