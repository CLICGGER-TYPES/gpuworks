package credentialrotation

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	agentapp "gpuworks.ai/gpuworks/internal/agent/app"
	"gpuworks.ai/gpuworks/internal/proto"
	serverapp "gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/provider"
	zstackcloud "gpuworks.ai/gpuworks/internal/server/provider/zstack/cloud"
	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
	"gpuworks.ai/gpuworks/internal/testenv/apiwire"
)

// cloudFixture is a ZStack Cloud account with two GPU hosts, and the SSH
// installer the Cloud driver hands an install to. The Cloud API checks the
// AccessKey signature of every request and is read-only but for the KVM
// shell action, which it refuses (the account may not run scripts on its
// hosts), so an install logs in with the password it is given. The
// installer records the platform key the server handed it and starts a real
// agent with the node token the server issued, as an installed host would.
type cloudFixture struct {
	t   *testing.T
	api *httptest.Server

	mu sync.Mutex
	// platformKeys are the fingerprints of the platform keys installs were
	// handed, by host address.
	platformKeys map[string]string
}

func newCloudFixture(t *testing.T) *cloudFixture {
	t.Helper()
	c := &cloudFixture{t: t, platformKeys: map[string]string{}}
	c.api = httptest.NewServer(http.HandlerFunc(c.serve))
	t.Cleanup(c.api.Close)
	return c
}

func (c *cloudFixture) serve(w http.ResponseWriter, r *http.Request) {
	if !validCloudAccessKey(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodPut && r.URL.Path == "/v1/hosts/kvm/actions" {
		w.WriteHeader(http.StatusServiceUnavailable)
		io.WriteString(w, `{"error":{"code":"ID.1002","details":"permission denied"}}`)
		return
	}
	if r.Method != http.MethodGet {
		c.t.Errorf("an install changed the Cloud: %s %s", r.Method, r.URL)
		http.Error(w, "read only", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/v1/hosts":
		io.WriteString(w, `{"inventories":[{"uuid":"host-before","name":"Host before","managementIp":"192.0.2.10","hypervisorType":"KVM","status":"Connected","state":"Enabled"},{"uuid":"host-after","name":"Host after","managementIp":"192.0.2.11","hypervisorType":"KVM","status":"Connected","state":"Enabled"}]}`)
	case "/v1/gpu-device/gpu-devices":
		io.WriteString(w, `{"inventories":[{"uuid":"gpu-a","hostUuid":"host-before","pciDeviceAddress":"0000:01:00.0","state":"Enabled","allocateStatus":"Unallocated"},{"uuid":"gpu-b","hostUuid":"host-after","pciDeviceAddress":"0000:01:00.0","state":"Enabled","allocateStatus":"Unallocated"}]}`)
	case "/v1/resource-configurations/host-before/kvm/reservedMemory", "/v1/resource-configurations/host-after/kvm/reservedMemory":
		io.WriteString(w, `{"value":"4G","effectiveConfigs":[]}`)
	case "/v1/resource-configurations/host-before/kvm/reservedCpu", "/v1/resource-configurations/host-after/kvm/reservedCpu":
		io.WriteString(w, `{"value":"2","effectiveConfigs":[]}`)
	default:
		c.t.Errorf("unexpected Cloud path %s", r.URL)
		http.NotFound(w, r)
	}
}

// validCloudAccessKey checks the request's ZStack AccessKey signature over
// the method, date and path with the fixture's secret.
func validCloudAccessKey(r *http.Request) bool {
	date := r.Header.Get("Date")
	when, err := time.Parse("Mon, 02 Jan 2006 15:04:05 -07:00", date)
	if err != nil || time.Since(when).Abs() > 15*time.Minute {
		return false
	}
	mac := hmac.New(sha1.New, []byte("test-access-secret"))
	mac.Write([]byte(r.Method + "\n" + date + "\n" + r.URL.Path))
	expected := "ZStack test-access-key:" + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(r.Header.Get("Authorization")), []byte(expected))
}

// install is the SSH installer the Cloud driver calls.
func (c *cloudFixture) install(ctx context.Context, req provision.SSHInstallRequest) (provision.SSHInstallReport, error) {
	if req.Password != "ssh-secret" || req.Token == "" || req.ServerURL == "" {
		return provision.SSHInstallReport{}, fmt.Errorf("install of %s lost its password or node identity", req.Target)
	}
	if req.PlatformKey == nil || req.PlatformKey.Fingerprint == "" {
		return provision.SSHInstallReport{}, fmt.Errorf("install of %s was handed no platform key", req.Target)
	}
	c.mu.Lock()
	c.platformKeys[req.Target] = req.PlatformKey.Fingerprint
	c.mu.Unlock()
	driver := testenv.NewFakeDriver("docker")
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	ag := agentapp.New(agentapp.Config{
		NodeLogs:  agentapp.NoNodeLogs,
		ServerURL: req.ServerURL, Token: req.Token, StateDir: c.t.TempDir(), Driver: driver, ForceDriver: "docker", DataLane: true,
		Prober: testenv.NewFakeProber([]proto.GPUInfo{{Index: 0, UUID: "GPU-" + req.Target, Name: "A100", Vendor: "nvidia", PCIeBDF: "0000:01:00.0", MemoryTotalBytes: 80 << 30, Healthy: true}}),
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	done := make(chan struct{})
	go func() { defer close(done); _ = ag.Run(runCtx) }()
	c.t.Cleanup(func() { cancel(); <-done; driver.CloseAll() })
	return provision.SSHInstallReport{Host: req.Target, User: req.User, Port: req.Port}, nil
}

func (c *cloudFixture) platformKeyFor(host string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.platformKeys[host]
}

type installerFunc func(context.Context, provision.SSHInstallRequest) (provision.SSHInstallReport, error)

func (f installerFunc) InstallSSH(ctx context.Context, req provision.SSHInstallRequest) (provision.SSHInstallReport, error) {
	return f(ctx, req)
}

// cloudDriver is the production Cloud driver with the fixture's installer and
// a precheck that answers for the hosts' documentation addresses, which have
// no SSH server behind them.
type cloudDriver struct {
	*zstackcloud.Driver
	installer provision.Installer
}

func (d *cloudDriver) NewDriver(st provider.DriverHost, svc *provider.Service, _ provision.Installer) provider.Driver {
	svc.SetSSHPrechecker(precheckPasses{})
	return d.Driver.NewDriver(st, svc, d.installer)
}

// precheckPasses is the hosts' SSH precheck, which this row does not test:
// a login with the password the install carries passes, any other is
// refused as a host's sshd refuses it, and a request naming no host fails.
type precheckPasses struct{}

func (precheckPasses) PrecheckSSH(_ context.Context, req provision.SSHPrecheckRequest) (provision.SSHPrecheckReport, error) {
	user, host, port, err := provision.ParseTarget(req.Target, req.User, req.Port)
	if err != nil {
		return provision.SSHPrecheckReport{}, err
	}
	report := provision.SSHPrecheckReport{Target: req.Target, User: user, Host: host, Port: port}
	if req.Password != "ssh-secret" {
		report.Checks = []provision.CheckResult{{ID: "ssh_auth", Status: "fail", Message: "permission denied"}}
		return report, nil
	}
	report.Checks = []provision.CheckResult{{ID: "ssh_auth", Status: "pass", Message: "password accepted"}}
	return report, nil
}

// newEnv builds the server with the fixture's Cloud driver registered for
// the server's construction only, as the Cloud integration tests do.
func (c *cloudFixture) newEnv(t *testing.T, configure func(*serverapp.Config)) *testenv.Env {
	t.Helper()
	driver := &cloudDriver{Driver: zstackcloud.New(), installer: installerFunc(c.install)}
	original, ok := provider.Get(driver.Name())
	if !ok {
		t.Fatal("the Cloud driver is not registered")
	}
	provider.Register(driver)
	defer provider.Register(original)
	return testenv.NewOnDiskConfigured(t, configure)
}

// addProvider adds the Cloud account and syncs it, returning its path.
func (w *world) addProvider(t testing.TB) string {
	t.Helper()
	var created struct {
		ID uint `json:"id"`
	}
	decode(t, callT(t, w.admin, http.MethodPost, "/api/v1/providers", map[string]any{"kind": "zstack", "name": "Cloud", "endpoint": w.cloud.api.URL,
		"public_key": "test-access-key", "private_key": "test-access-secret"}, http.StatusCreated), &created)
	path := fmt.Sprintf("/api/v1/providers/%d", created.ID)
	callT(t, w.admin, http.MethodPost, path+"/sync", map[string]any{}, http.StatusOK)
	return path
}

// installCloudHost installs one Cloud host and waits until its node is
// online with its GPU; it returns the node's UUID.
func (w *world) installCloudHost(t testing.TB, providerPath, hostID string) string {
	t.Helper()
	callT(t, w.admin, http.MethodPost, providerPath+"/install", map[string]any{"external_id": hostID, "password": "ssh-secret", "ssh_key_pem": "",
		"ssh_connection_id": "auto", "connect_mode": "agent_dial", "server_url": w.env.URL()}, http.StatusOK)
	var nodeUUID, seen string
	ok := w.env.EventuallyNoFail(60*time.Second, func() bool {
		var instances []struct {
			ExternalID string `json:"external_id"`
			NodeID     uint   `json:"node_id"`
		}
		if err := apiwire.UnmarshalList(callT(t, w.admin, http.MethodGet, providerPath+"/instances", nil, http.StatusOK), &instances); err != nil {
			t.Fatal(err)
		}
		for _, inst := range instances {
			if inst.ExternalID != hostID || inst.NodeID == 0 {
				continue
			}
			node, err := w.env.Store().NodeByID(inst.NodeID)
			if err != nil {
				seen = err.Error()
				return false
			}
			seen = fmt.Sprintf("state=%s gpus=%d", node.State, node.GPUCount)
			nodeUUID = node.UUID
			return node.State == store.NodeStateOnline && node.GPUCount > 0
		}
		seen = "host not linked to a node"
		return false
	})
	if !ok {
		t.Fatalf("Cloud host %s did not come online: %s", hostID, seen)
	}
	return nodeUUID
}

// jsonField reads one top-level string field.
func jsonField(t testing.TB, raw []byte, field string) string {
	t.Helper()
	var m map[string]any
	decode(t, raw, &m)
	s, _ := m[field].(string)
	return s
}
