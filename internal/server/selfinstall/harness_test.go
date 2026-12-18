package selfinstall

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/serverconfig"
	"gpuworks.ai/gpuworks/internal/testenv/testport"
)

// site is an in-process release server: it publishes a release manifest and the
// artifacts the manifest describes, which is exactly what the real download
// site does.
type site struct {
	*httptest.Server
	Release Release
	// Bodies maps an artifact name to its bytes, so a test can corrupt one and
	// watch the checksum reject it.
	Bodies map[string][]byte
}

// newSite publishes a release holding one artifact for the running platform,
// served on ln.
func newSite(t *testing.T, releaseID string, binary []byte, ln net.Listener) *site {
	t.Helper()
	goos, goarch := currentPlatform()
	name := fmt.Sprintf("gpuworks-%s-%s-%s.tar.gz", releaseID, goos, goarch)
	archive := tarGz(t, map[string]string{binaryName: string(binary)})
	s := &site{
		Release: Release{
			ReleaseID: releaseID,
			Commit:    "deadbeef",
			BuildAt:   "2026-01-01T00:00:00Z",
			Channel:   "preview",
			Files: []ReleaseFile{{
				OS: goos, Arch: goos + "-" + goarch, GoArch: goarch,
				Name: name, Size: int64(len(archive)), SHA256: sha256Hex(archive),
			}},
		},
		Bodies: map[string][]byte{name: archive},
	}
	mux := http.NewServeMux()
	mux.HandleFunc(releasePath, func(w http.ResponseWriter, _ *http.Request) {
		if err := json.NewEncoder(w).Encode(s.Release); err != nil {
			t.Errorf("encode release: %v", err)
		}
	})
	mux.HandleFunc(downloadPath, func(w http.ResponseWriter, req *http.Request) {
		body, ok := s.Bodies[strings.TrimPrefix(req.URL.Path, downloadPath)]
		if !ok {
			http.NotFound(w, req)
			return
		}
		_, _ = w.Write(body)
	})
	s.Server = httptest.NewUnstartedServer(mux)
	s.Server.Listener.Close()
	s.Server.Listener = ln
	s.Server.Start()
	t.Cleanup(s.Close)
	return s
}

// baseURL is what --base-url would be set to.
func (s *site) baseURL() string { return s.Server.URL }

// corrupt swaps the bytes served for an artifact without touching what the
// manifest promises, which is what a broken transfer looks like from here.
func (s *site) corrupt(name string, body []byte) {
	if _, ok := s.Bodies[name]; !ok {
		panic("no artifact named " + name)
	}
	s.Bodies[name] = body
}

// harness wires an Installer to fakes. Every field a test may want to steer is
// settable before the command runs; the zero value is a root install on a
// systemd host that answers health checks immediately.
type harness struct {
	t         *testing.T
	layout    Layout
	run       *fakeRunner
	installer *Installer
	deps      Deps
	site      *site

	io     *IO
	out    bytes.Buffer
	errOut bytes.Buffer

	mu        sync.Mutex
	systemd   bool
	launchd   bool
	terminal  bool
	healthErr error
	// healthVersion is the version /healthz reports; empty is a body that
	// names none, which the readiness wait accepts as any version.
	healthVersion string
	starts        [][]string
	nextPID       int
	freeBytes     uint64
	users         map[string]bool
	binaries      map[string]bool
	now           time.Time
	stdin         string
	// searchPaths are the systemd search paths uninstall reads, besides the
	// unit's own directory.
	searchPaths []string
	// reserved are the addresses freeAddr handed out. They are closed again
	// at once; fixtureListener keeps the release site and channel mirrors off
	// them, for a host whose kernel may hand out ports that low.
	reserved map[string]bool
	// listen opens a fixture server's listener; nil is a loopback port the
	// kernel picks. A test sets it to offer a chosen address first.
	listen func() (net.Listener, error)
}

func newHarness(t *testing.T, dir string) *harness {
	t.Helper()
	// Temporary roots may be aliases (macOS /var/folders or a symlink TMPDIR).
	// Ordinary fixtures use canonical paths; symlink tests override them explicitly.
	layout := NewLayout(dir, "", "")
	canonical, err := resolveUninstallPath(layout.Dir)
	if err != nil {
		t.Fatalf("resolve fixture directory: %v", err)
	}
	// Go's t.TempDir() creates its per-call subdirectory with 0777&^umask,
	// which lands at 0775 under Ubuntu's default 002 umask. Normalize bare
	// 0775 temp directories to 0755 so fixtures model root-owned 0755 dirs
	// consistently across host umasks without altering explicit test modes.
	tempRoot, _ := filepath.EvalSymlinks(os.TempDir())
	for _, p := range []string{canonical, filepath.Dir(canonical)} {
		if tempRoot != "" && p != tempRoot && pathWithin(tempRoot, p) {
			if info, statErr := os.Lstat(p); statErr == nil && info.Mode() == os.ModeDir|0o775 {
				_ = os.Chmod(p, 0o755)
			}
		}
	}
	layout = NewLayout(canonical, "", "")
	h := &harness{
		t:         t,
		layout:    layout,
		run:       newFakeRunner(),
		systemd:   true,
		nextPID:   4242,
		users:     map[string]bool{},
		binaries:  map[string]bool{SudoProgram: true, "systemctl": true, "useradd": true, "ps": true},
		now:       time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC),
		freeBytes: 10 << 30,
	}
	h.layout.UnitDir = mustEvalSymlinks(t, t.TempDir())
	h.layout.LaunchdDir = mustEvalSymlinks(t, t.TempDir())
	// A complete process-table fixture with no server from this installation.
	h.run.output["ps -ww -axo pid=,command="] = "1 /sbin/init\n"
	h.deps = Deps{
		Run: h.run,
		// The running server's command line, as the unit install writes
		// starts it; the console upgrade's start preflight reuses it.
		ServeArgs: []string{"serve", "--config", layout.ConfigPath()},
		Now:       func() time.Time { return h.now },
		Sleep: func(context.Context, time.Duration) {
			// Sleeps are counted in attempts, so tests never wait.
		},
		StartDetached: func(_ context.Context, cmd Command) (int, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.starts = append(h.starts, append([]string{cmd.Path}, cmd.Args...))
			return h.nextPID, nil
		},
		// The installer runs as an ordinary operator holding a sudo ticket. A
		// fake 0 here would send writes straight to /etc instead of through the
		// runner the test observes.
		Euid:       func() int { return 1000 },
		LookupUser: func(name string) bool { return h.users[name] },
		// The fixture tree lives under the test's 0700 temporary directory,
		// which only the account running the suite can enter.
		LookupAccount: func(string) (Account, error) {
			return Account{UID: strconv.Itoa(os.Getuid()), GroupIDs: []string{strconv.Itoa(os.Getgid())}}, nil
		},
		LookupGroup:    credentialGroupFixture,
		HasBinary:      func(name string) bool { return h.binaries[name] },
		SystemdRunning: func() bool { return h.systemd },
		LaunchdRunning: func() bool { return h.launchd },
		FreeBytes:      func(string) (uint64, error) { return h.freeBytes, nil },
		Health:         func(context.Context, string) (string, error) { return h.healthVersion, h.healthErr },
		HealthTimeout:  time.Second,
		StopTimeout:    time.Second,
		// A fresh install binds the address of the default route; a fixed one
		// keeps the suite independent of the host.
		Host: serverconfig.Host{RouteIP: func() (net.IP, error) { return net.ParseIP("192.0.2.10"), nil }},
	}
	h.io = &IO{
		In:         &scriptedInput{h: h},
		Out:        &h.out,
		Err:        &h.errOut,
		IsTerminal: func() bool { return h.terminal },
	}
	// Uninstall looks for drop-ins in a directory of the test's, never in
	// the host's /etc, /run and /usr/lib.
	h.searchPaths = []string{mustEvalSymlinks(t, t.TempDir())}
	h.installer = New(h.layout, h.deps, h.io).WithSystemdSearchPaths(h.searchPaths...)
	return h
}

// scriptedInput serves the interactive answers a test wrote into h.stdin.
type scriptedInput struct{ h *harness }

func (r *scriptedInput) Read(p []byte) (int, error) {
	if r.h.stdin == "" {
		// A terminal whose input ran out reads like one where the operator
		// pressed Ctrl-D: an empty answer.
		return 0, io.EOF
	}
	n := copy(p, r.h.stdin)
	r.h.stdin = r.h.stdin[n:]
	return n, nil
}

// useSite publishes a release and points the installer's HTTP client at it.
func (h *harness) useSite(releaseID string, binary []byte) *site {
	h.t.Helper()
	h.site = newSite(h.t, releaseID, binary, h.fixtureListener())
	h.deps.Client = h.site.Client()
	h.installer = New(h.layout, h.deps, h.io).WithSystemdSearchPaths(h.searchPaths...)
	return h.site
}

// installSelf points the installer at a fixture file instead of the test binary.
func (h *harness) installSelf(content string) string {
	path := filepath.Join(h.t.TempDir(), "gpuworks-source")
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		h.t.Fatalf("write fixture binary: %v", err)
	}
	h.installer.WithSelf(path)
	return path
}

// quiet returns an install request that never prompts. It carries the defaults
// the command line supplies when the operator leaves the flags out.
func (h *harness) quiet() InstallRequest {
	return InstallRequest{
		Quiet:          true,
		Addr:           h.freeAddr(),
		AddrSet:        true,
		TrustedProxies: DefaultTrustedProxies,
	}
}

// fixtureListener is a listener for a fixture server (the release site, a
// channel mirror) on an address freeAddr never reserved: upgrade binds the
// installation's address after stopping its service, and finds it held when
// a fixture server happens to listen there. Reserve the installation's
// addresses before starting the fixture servers.
func (h *harness) fixtureListener() net.Listener {
	h.t.Helper()
	listen := h.listen
	if listen == nil {
		listen = func() (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") }
	}
	for attempt := 0; ; attempt++ {
		ln, err := listen()
		if err != nil {
			h.t.Fatalf("listen for a fixture server: %v", err)
		}
		if !h.reserved[ln.Addr().String()] {
			return ln
		}
		ln.Close()
		if attempt == 10 {
			h.t.Fatalf("fixture servers keep landing on a reserved address")
		}
	}
}

// freeAddr is a loopback address nothing is listening on. Preflight really
// binds the port, so a fixed one would make the suite depend on the host.
// Nothing holds the port between here and the install binding it, so it
// comes from testport's pool below the kernel's ephemeral range, where
// another process's outgoing connection or port-0 listener never lands.
func (h *harness) freeAddr() string {
	h.t.Helper()
	addr := testport.Address(h.t)
	if h.reserved == nil {
		h.reserved = map[string]bool{}
	}
	h.reserved[addr] = true
	return addr
}

// unitFile is the unit content install handed to systemd, whether the process
// wrote it directly or through `sudo tee`.
func (h *harness) unitFile() string {
	h.t.Helper()
	if content, ok := h.run.writtenFile(h.layout.UnitPath()); ok {
		return content
	}
	return readFile(h.t, h.layout.UnitPath())
}

// mustInstall runs an install that is expected to succeed.
func (h *harness) mustInstall(req InstallRequest) InstallReport {
	h.t.Helper()
	report, err := h.installer.Install(context.Background(), req)
	if err != nil {
		h.t.Fatalf("install: %v (stderr: %s)", err, h.errOut.String())
	}
	return report
}

// existingInstall is what writeExistingInstall laid down.
type existingInstall struct {
	ReleaseID string
	Addr      string
}

// stagedBinaryPaths returns the console/nohup staging path (tmp/), the
// root-owned CLI private staging path (.upgrade-staging/), and the private
// archive probe placeholder (<archive-probe>/gpuworks.new).
func (h *harness) stagedBinaryPaths() []string {
	return []string{
		filepath.Join(h.layout.TmpDir(), binaryName+".new"),
		filepath.Join(h.layout.upgradeStagingDir(), binaryName+".new"),
		"<archive-probe>/" + binaryName + ".new",
	}
}

// writeExistingInstall lays down what an earlier install would have left: the
// binary (which reports releaseID), server.yaml, a systemd unit running as the
// service account, and a database with an admin account in it.
func (h *harness) writeExistingInstall(releaseID string) existingInstall {
	h.t.Helper()
	if err := os.MkdirAll(h.layout.DataDir, 0o755); err != nil {
		h.t.Fatalf("mkdir data: %v", err)
	}
	if err := os.MkdirAll(h.layout.Dir, 0o755); err != nil {
		h.t.Fatalf("mkdir dir: %v", err)
	}
	writeFile(h.t, h.layout.Binary(), "old binary", 0o755)
	writeFile(h.t, filepath.Join(h.layout.DataDir, "gpuworks.db"), "old database", 0o600)
	writeFile(h.t, filepath.Join(h.layout.DataDir, "master.key"), "old key", 0o600)
	// Upgrade really binds the address after stopping the service, so a fixed
	// port would make the suite depend on what the host runs.
	existing := existingInstall{ReleaseID: releaseID, Addr: h.freeAddr()}
	cfg := serverconfig.File{
		Listen:  serverconfig.Listen{Console: []string{existing.Addr}},
		DataDir: h.layout.DataDir,
		Log:     serverconfig.Log{File: h.layout.LogFile(), MaxSize: DefaultLogMaxSize, Keep: DefaultLogKeep},
	}
	if !h.layout.InSharedRoot() {
		if err := os.MkdirAll(h.layout.sharedConfigDir(), 0o755); err != nil {
			h.t.Fatalf("mkdir server-config: %v", err)
		}
		if err := serverconfig.Write(h.layout.sharedConfigFile(), cfg, 0o664); err != nil {
			h.t.Fatalf("write server-config/server.yaml: %v", err)
		}
		alias := serverconfig.Path(h.layout.Dir)
		_ = os.Remove(alias)
		if err := os.Symlink(sharedConfigAlias, alias); err != nil {
			h.t.Fatalf("symlink server.yaml: %v", err)
		}
		h.deps.ServeArgs = []string{"serve", "--config", h.layout.ConfigPath()}
		h.installer.deps.ServeArgs = h.deps.ServeArgs
	} else {
		h.writeConfig(cfg)
	}
	writeFile(h.t, h.layout.UnitPath(), RenderUnit(UnitConfig{
		Binary: h.layout.Binary(), ConfigPath: h.layout.ConfigPath(), DataDir: h.layout.DataDir, ServiceUser: DefaultServiceUser,
	}), 0o644)
	h.reportsRelease(releaseID)
	return existing
}

// writeConfig replaces the installation's server.yaml.
func (h *harness) writeConfig(f serverconfig.File) {
	h.t.Helper()
	if err := serverconfig.Write(h.layout.ConfigPath(), f, 0o664); err != nil {
		h.t.Fatalf("write server.yaml: %v", err)
	}
}

// config reads the installation's server.yaml.
func (h *harness) config() serverconfig.File {
	h.t.Helper()
	f, err := serverconfig.Load(h.layout.ConfigPath())
	if err != nil {
		h.t.Fatalf("read server.yaml: %v", err)
	}
	return f
}

// reportsRelease makes the installed binary answer `version` with releaseID.
func (h *harness) reportsRelease(releaseID string) {
	h.run.mu.Lock()
	defer h.run.mu.Unlock()
	h.run.output[h.layout.Binary()+" version"] = "gpuworks " + releaseID + " (deadbeef, 2026-01-01)\n"
}

// supervisedByNohup removes the unit, which is what marks the systemd mode.
func (h *harness) supervisedByNohup() {
	h.t.Helper()
	if err := os.Remove(h.layout.UnitPath()); err != nil && !os.IsNotExist(err) {
		h.t.Fatal(err)
	}
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// tarGz builds a release archive from member name to content.
func tarGz(t *testing.T, members map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	writer := tar.NewWriter(gz)
	names := make([]string, 0, len(members))
	for name := range members {
		names = append(names, name)
	}
	for _, name := range names {
		content := members[name]
		header := &tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatalf("tar header %s: %v", name, err)
		}
		if _, err := writer.Write([]byte(content)); err != nil {
			t.Fatalf("tar body %s: %v", name, err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// The runner maps service identity to this process for local filesystem tests.
// The group lookup must report that same identity, rather than inventing a
// successful chown to an unrelated host account.
func credentialGroupFixture(name string) (*user.Group, error) {
	if name != DefaultCredentialGroup {
		return nil, user.UnknownGroupError(name)
	}
	return &user.Group{Name: name, Gid: strconv.Itoa(os.Getegid())}, nil
}
