package compshare

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/provision"
)

func testSSHKeyPair(t *testing.T) (ssh.Signer, ssh.PublicKey) {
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
	return signer, sshPub
}

func startTestSSHServerWithKey(t *testing.T, signer ssh.Signer, password string) (string, int) {
	t.Helper()
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(meta ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if meta.User() == "root" && string(pw) == password {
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

func TestFailoverNewLeaderVerifiesReplicatedHostKeyAndRejectsMITM(t *testing.T) {
	replicated := newMemoryInstanceHostKeys()
	leaderA := New().WithHostKeyStore(replicated, "").(*Driver)
	leaderB := New().WithHostKeyStore(replicated, "").(*Driver)

	signerA, pubA := testSSHKeyPair(t)
	signerMITM, _ := testSSHKeyPair(t)
	fpA := hostKeyFingerprint(pubA)

	hostA, portA := startTestSSHServerWithKey(t, signerA, "pw")
	hostMITM, portMITM := startTestSSHServerWithKey(t, signerMITM, "pw")

	auth := provision.SSHAuth{Mode: provision.AuthPassword, Password: "pw"}

	// Leader A connects to uhost-1 for the first time: TOFU records fpA in the
	// replicated store keyed by external ID.
	client, _, err := provision.DialSSH(context.Background(), "root", hostA, portA, auth, 5*time.Second, leaderA.HostKeysForInstance("uhost-1"))
	if err != nil {
		t.Fatalf("leader A first trust failed: %v", err)
	}
	_ = client.Close()

	stored, found, err := replicated.LookupHostKey(providerKindCompShare, "uhost-1")
	if err != nil || !found || stored != fpA {
		t.Fatalf("replicated pin = (%q, %v, %v), want (%q, true, nil)", stored, found, err, fpA)
	}

	// Leader failover: Leader B has no local host-key file and verifies against
	// the replicated pin. Same host key succeeds.
	client, _, err = provision.DialSSH(context.Background(), "root", hostA, portA, auth, 5*time.Second, leaderB.HostKeysForInstance("uhost-1"))
	if err != nil {
		t.Fatalf("leader B matching host key failed: %v", err)
	}
	_ = client.Close()

	// MITM / changed host key for the same instance uhost-1 is rejected by
	// Leader B with SSH_HOST_KEY_MISMATCH (never re-TOFUed or overwritten).
	_, _, err = provision.DialSSH(context.Background(), "root", hostMITM, portMITM, auth, 5*time.Second, leaderB.HostKeysForInstance("uhost-1"))
	if err == nil {
		t.Fatal("leader B accepted a changed host key after failover")
	}
	if code, ok := provision.FailureCode(err); !ok || code != messages.ErrorSSHHostKeyMismatch {
		t.Fatalf("failure code = (%q, %v) for %v, want %s", code, ok, err, messages.ErrorSSHHostKeyMismatch)
	}
	storedAfter, _, _ := replicated.LookupHostKey(providerKindCompShare, "uhost-1")
	if storedAfter != fpA {
		t.Fatalf("replicated pin was overwritten: got %q, want %q", storedAfter, fpA)
	}

	// A brand-new CompShare instance uhost-2 reusing the same endpoint address
	// with a different host key is accepted under its own external ID.
	client, _, err = provision.DialSSH(context.Background(), "root", hostMITM, portMITM, auth, 5*time.Second, leaderB.HostKeysForInstance("uhost-2"))
	if err != nil {
		t.Fatalf("different instance on reused address failed: %v", err)
	}
	_ = client.Close()
}

type failingHostKeyStore struct {
	lookupErr error
	trustErr  error
}

func (f failingHostKeyStore) LookupHostKey(string, string) (string, bool, error) {
	return "", false, f.lookupErr
}

func (f failingHostKeyStore) TrustHostKey(string, string, string, string) (string, bool, error) {
	return "", false, f.trustErr
}

func (f failingHostKeyStore) InstanceExternalIDsForEndpoint(string, string) ([]string, error) {
	return nil, f.lookupErr
}

func TestVerifyHostKeyDoesNotTOFUOnStoreError(t *testing.T) {
	d := New().WithHostKeyStore(failingHostKeyStore{lookupErr: errors.New("dqlite unavailable")}, "").(*Driver)
	verifier := d.HostKeysForInstance("uhost-err").(provision.HostKeyVerifier)
	if err := verifier.VerifyHostKey("192.0.2.10:22", "SHA256:abc"); err == nil {
		t.Fatal("expected lookup error, got nil")
	}

	dWriteFail := New().WithHostKeyStore(failingHostKeyStore{trustErr: errors.New("not leader")}, "").(*Driver)
	verifier = dWriteFail.HostKeysForInstance("uhost-err").(provision.HostKeyVerifier)
	if err := verifier.VerifyHostKey("192.0.2.10:22", "SHA256:abc"); err == nil {
		t.Fatal("expected trust write error, got nil")
	}
}

func TestVerifyHostKeyConcurrentRace(t *testing.T) {
	replicated := newMemoryInstanceHostKeys()
	d := New().WithHostKeyStore(replicated, "").(*Driver)

	const workers = 12
	errs := make([]error, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			v := d.HostKeysForInstance("uhost-concurrent").(provision.HostKeyVerifier)
			errs[idx] = v.VerifyHostKey("192.0.2.50:22", fmt.Sprintf("SHA256:key-%02d", idx))
		}(i)
	}
	close(start)
	wg.Wait()

	accepted := 0
	mismatches := 0
	for _, err := range errs {
		if err == nil {
			accepted++
			continue
		}
		if code, ok := provision.FailureCode(err); ok && code == messages.ErrorSSHHostKeyMismatch {
			mismatches++
			continue
		}
		t.Fatalf("unexpected error: %v", err)
	}
	if accepted != 1 || mismatches != workers-1 {
		t.Fatalf("accepted=%d mismatches=%d, want 1 and %d", accepted, mismatches, workers-1)
	}
}

func TestInstallAgentWithReportRejectsHostKeyMismatchWithoutRetry(t *testing.T) {
	replicated := newMemoryInstanceHostKeys()
	if _, _, err := replicated.TrustHostKey(providerKindCompShare, "uhost-pinned", "SHA256:expected-pin", "127.0.0.1:22"); err != nil {
		t.Fatal(err)
	}
	d := New().WithHostKeyStore(replicated, "").(*Driver)
	signerMITM, _ := testSSHKeyPair(t)
	host, port := startTestSSHServerWithKey(t, signerMITM, "pw")

	_, err := d.InstallAgentWithReport(context.Background(), provider.Credentials{}, provider.InstallRequest{
		Instance: provider.Instance{
			ExternalID: "uhost-pinned",
			PublicIP:   host,
			SSHPort:    port,
			SSHUser:    "root",
		},
		ServerURL:       "https://gw.example",
		Token:           "tok",
		Password:        "pw",
		ReadAgentBinary: func(string) ([]byte, error) { return []byte("bin"), nil },
	})
	if err == nil {
		t.Fatal("expected host-key mismatch error")
	}
	if code, ok := provision.FailureCode(err); !ok || code != messages.ErrorSSHHostKeyMismatch {
		t.Fatalf("code = (%q, %v) for %v, want %s", code, ok, err, messages.ErrorSSHHostKeyMismatch)
	}
	if provider.IsRetryableSSHConnectionError(err) {
		t.Fatalf("host-key mismatch must not be wrapped as retryable connection error: %v", err)
	}
}
