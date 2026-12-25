package provider_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/provider/compshare"
	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func testHostKeyPair(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(sshPub.Marshal())
	fp := "SHA256:" + strings.TrimRight(base64.RawStdEncoding.EncodeToString(sum[:]), "=")
	return signer, fp
}

func startSSHListener(t *testing.T, signer ssh.Signer) (string, int) {
	t.Helper()
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(meta ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if meta.User() == "root" && string(pw) == "pw" {
				return nil, nil
			}
			return nil, errors.New("denied")
		},
	}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, chans, reqs, err := ssh.NewServerConn(conn, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					ch, requests, err := nc.Accept()
					if err != nil {
						continue
					}
					go func() {
						defer ch.Close()
						for req := range requests {
							_ = req.Reply(req.Type == "exec", nil)
							if req.Type == "exec" {
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
								return
							}
						}
					}()
				}
			}()
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return addr.IP.String(), addr.Port
}

func TestCompShareHostKeysReplicatedAcrossServicesAndLegacyImport(t *testing.T) {
	if prev, ok := provider.Get("compshare"); ok {
		t.Cleanup(func() { provider.Register(prev) })
	}
	provider.Register(compshare.New())

	st, err := store.Open(filepath.Join(t.TempDir(), "replicated.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	box, err := auth.NewSecretbox("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}

	// Seed a CompShare account and two instances: one reached via PublicIP:SSHPort
	// and one reached via SSHConnections JSON.
	cipher, err := box.Encrypt([]byte(`{"public_key":"pub","private_key":"priv"}`))
	if err != nil {
		t.Fatal(err)
	}
	acct, err := st.CreateProvider(&store.Provider{Name: "cs", Kind: "compshare", CredsCipher: cipher})
	if err != nil {
		t.Fatal(err)
	}
	signerDirect, fpDirect := testHostKeyPair(t)
	hostDirect, portDirect := startSSHListener(t, signerDirect)
	signerMITM, _ := testHostKeyPair(t)
	hostMITM, portMITM := startSSHListener(t, signerMITM)

	connsJSON, err := json.Marshal([]provider.SSHConnection{
		{ID: "proxy", Type: "proxy", Host: "podtcp.compshare.cn", Port: 31022, User: "root", InstallSupported: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertProviderInstance(&store.ProviderInstance{
		ProviderID: acct.ID, ExternalID: "uhost-direct", PublicIP: hostDirect, SSHPort: portDirect, SSHUser: "root", Power: string(provider.PowerRunning),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertProviderInstance(&store.ProviderInstance{
		ProviderID: acct.ID, ExternalID: "cpod-proxy", SSHConnections: string(connsJSON), Power: string(provider.PowerRunning),
	}); err != nil {
		t.Fatal(err)
	}

	// Leader A starts with a legacy compshare-hostkeys.json file.
	dirA := t.TempDir()
	legacy := map[string]string{
		net.JoinHostPort(hostDirect, strconv.Itoa(portDirect)): fpDirect,
		"podtcp.compshare.cn:31022":                            "SHA256:legacy-proxy-pin",
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirA, "compshare-hostkeys.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	svcA := provider.NewService(st, box)
	svcA.SetDataDir(dirA)
	svcA.ConfigureDrivers(nil)
	if err := svcA.ImportLegacyHostKeys(); err != nil {
		t.Fatalf("ImportLegacyHostKeys: %v", err)
	}

	// Legacy file is renamed aside once all entries are imported.
	if _, err := os.Stat(filepath.Join(dirA, "compshare-hostkeys.json.imported")); err != nil {
		t.Fatalf("expected legacy file renamed to .imported: %v", err)
	}
	for id, want := range map[string]string{
		"uhost-direct": fpDirect,
		"cpod-proxy":   "SHA256:legacy-proxy-pin",
	} {
		row, err := st.ProviderSSHHostKeyByInstance("compshare", id)
		if err != nil || row.Fingerprint != want {
			t.Fatalf("replicated pin for %s = (%+v, %v), want %q", id, row, err, want)
		}
	}

	// Failover to Leader B (fresh data dir, no local compshare-hostkeys.json):
	// Leader B verifies against the replicated DB, not a local file.
	dirB := t.TempDir()
	svcB := provider.NewService(st, box)
	svcB.SetDataDir(dirB)
	svcB.ConfigureDrivers(nil)

	// Point uhost-direct's address to a MITM SSH server with a different key:
	// Leader B's CompShare driver must reject it with SSH_HOST_KEY_MISMATCH.
	drvB, _, err := svcB.DriverCredentials(acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	hkProv, ok := drvB.(provider.InstanceHostKeyProvider)
	if !ok {
		t.Fatal("compshare driver does not implement InstanceHostKeyProvider")
	}
	_, _, err = provision.DialSSH(context.Background(), "root", hostMITM, portMITM, provision.SSHAuth{Mode: provision.AuthPassword, Password: "pw"}, 5*time.Second, hkProv.HostKeysForInstance("uhost-direct"))
	if err == nil {
		t.Fatal("leader B accepted MITM host key for uhost-direct")
	}
	if code, ok := provision.FailureCode(err); !ok || code != messages.ErrorSSHHostKeyMismatch {
		t.Fatalf("code = (%q, %v) for %v, want %s", code, ok, err, messages.ErrorSSHHostKeyMismatch)
	}
}

func TestHAProvSvcAndTermProvSvcShareLegacyHandleOnRecycledEndpoint(t *testing.T) {
	if prev, ok := provider.Get("compshare"); ok {
		t.Cleanup(func() { provider.Register(prev) })
	}
	provider.Register(compshare.New())

	st, err := store.Open(filepath.Join(t.TempDir(), "ha.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	box, err := auth.NewSecretbox("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := box.Encrypt([]byte(`{"public_key":"pub","private_key":"priv"}`))
	if err != nil {
		t.Fatal(err)
	}
	acct, err := st.CreateProvider(&store.Provider{Name: "cs", Kind: "compshare", CredsCipher: cipher})
	if err != nil {
		t.Fatal(err)
	}

	// Start a real SSH server with the NEW host key that a brand-new instance
	// will serve on the recycled host:port after the old instance is replaced.
	signerNew, fpNew := testHostKeyPair(t)
	host, port := startSSHListener(t, signerNew)
	endpoint := net.JoinHostPort(host, strconv.Itoa(port))

	// Old instance was synced at this endpoint, and legacy compshare-hostkeys.json
	// holds the old instance's fingerprint for this endpoint.
	const fpOld = "SHA256:old-instance-pin"
	if err := st.UpsertProviderInstance(&store.ProviderInstance{
		ProviderID: acct.ID, ExternalID: "uhost-old", PublicIP: host, SSHPort: port, SSHUser: "root", Power: string(provider.PowerRunning),
	}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	raw, err := json.Marshal(map[string]string{endpoint: fpOld})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "compshare-hostkeys.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// Assemble provSvc and termProvSvc exactly as HA App does.
	termCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	termStore := st.WithTermContext(func() context.Context { return termCtx })
	provSvc := provider.NewService(st, box)
	provSvc.SetDataDir(dir)
	termProvSvc := provSvc.WithStore(termStore)
	provSvc.ConfigureDrivers(nil)
	termProvSvc.ConfigureDrivers(nil)

	// Leader term imports legacy host keys via termProvSvc and renames the file.
	if err := termProvSvc.ImportLegacyHostKeys(); err != nil {
		t.Fatalf("termProvSvc.ImportLegacyHostKeys: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "compshare-hostkeys.json.imported")); err != nil {
		t.Fatalf("expected legacy file renamed to .imported: %v", err)
	}

	// Now a brand-new instance uhost-new reuses the exact same host:port with
	// signerNew. provSvc must see the synchronized (now empty) legacy handle,
	// perform clean TOFU for uhost-new with fpNew, and NOT poison uhost-new with
	// fpOld from a stale snapshot.
	drvAPI, _, err := provSvc.DriverCredentials(acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	hkProv, ok := drvAPI.(provider.InstanceHostKeyProvider)
	if !ok {
		t.Fatal("compshare driver does not implement InstanceHostKeyProvider")
	}
	client, _, err := provision.DialSSH(context.Background(), "root", host, port, provision.SSHAuth{Mode: provision.AuthPassword, Password: "pw"}, 5*time.Second, hkProv.HostKeysForInstance("uhost-new"))
	if err != nil {
		t.Fatalf("provSvc connecting to new instance on recycled endpoint failed: %v", err)
	}
	_ = client.Close()

	// Verify both pins in the replicated DB are intact and distinct.
	oldRow, err := st.ProviderSSHHostKeyByInstance("compshare", "uhost-old")
	if err != nil || oldRow.Fingerprint != fpOld {
		t.Fatalf("uhost-old pin = (%+v, %v), want %q", oldRow, err, fpOld)
	}
	newRow, err := st.ProviderSSHHostKeyByInstance("compshare", "uhost-new")
	if err != nil || newRow.Fingerprint != fpNew {
		t.Fatalf("uhost-new pin = (%+v, %v), want %q", newRow, err, fpNew)
	}
}

func TestTwoAppsDoNotLeakLegacyHostKeyStateThroughGlobalPrototype(t *testing.T) {
	if prev, ok := provider.Get("compshare"); ok {
		t.Cleanup(func() { provider.Register(prev) })
	}
	provider.Register(compshare.New())

	st1, err := store.Open(filepath.Join(t.TempDir(), "app1.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st1.Close() })
	st2, err := store.Open(filepath.Join(t.TempDir(), "app2.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	box, err := auth.NewSecretbox("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}

	dir1 := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir1, "compshare-hostkeys.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir2 := t.TempDir()

	svc1 := provider.NewService(st1, box)
	svc1.SetDataDir(dir1)
	svc1.ConfigureDrivers(nil)

	svc2 := provider.NewService(st2, box)
	svc2.SetDataDir(dir2)
	svc2.ConfigureDrivers(nil)

	if err := svc1.ValidateLegacyHostKeys(); err == nil {
		t.Fatal("svc1 with damaged legacy file passed ValidateLegacyHostKeys")
	}
	if err := svc2.ValidateLegacyHostKeys(); err != nil {
		t.Fatalf("svc2 with clean dataDir was affected by svc1: %v", err)
	}
}
