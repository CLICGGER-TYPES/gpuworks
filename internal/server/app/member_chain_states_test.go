//go:build linux && dqlite

package app

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"gpuworks.ai/gpuworks/internal/server/agentbin"
	"gpuworks.ai/gpuworks/internal/server/offlinepkg"
	"gpuworks.ai/gpuworks/internal/server/webui"
	"gpuworks.ai/gpuworks/internal/version"
)

// The member states and paths of the outer chain contract beyond its first
// ones: what a member serves to agents and browsers (the install script, an
// agent download, a console page), a member whose proof is inside its
// readiness margin, one whose clock the leader's answers judge too far off,
// and one whose member certificate has expired. Their cells are in
// member_chain_contract_table_test.go.

// chainAgentName is the agent download every member serves, from its own
// data directory, as an operator's override is served.
const chainAgentName = "gpuworks-agent-linux-amd64"

var (
	chainAgentBinary  = "chain agent binary\n"
	chainConsoleIndex = "<!doctype html><title>chain console</title>\n"
)

// chainEntryAssets is what a member's router serves besides the API, wired
// as New wires it: the install script, and the console with the agent
// downloads and the offline package in front of it.
type chainEntryAssets struct {
	installScript http.HandlerFunc
	ui            http.Handler
}

func newChainEntryAssets(t *testing.T, business *App) chainEntryAssets {
	t.Helper()
	dataDir := t.TempDir()
	files, err := agentbin.Prepare(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	dlDir := filepath.Join(dataDir, "dl")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dlDir, chainAgentName), []byte(chainAgentBinary), 0o644); err != nil {
		t.Fatal(err)
	}
	readAgent := func(name string) ([]byte, error) { return files.Read(dlDir, name) }
	console := webui.HandlerFS(fstest.MapFS{"index.html": {Data: []byte(chainConsoleIndex)}})
	return chainEntryAssets{
		installScript: business.installHandler(),
		ui:            withDL(files.Handler(dlDir), offlinepkg.NewServer(filepath.Join(dataDir, "offline"), version.String(), readAgent), console),
	}
}

// chainClockAhead is how far member 1's wall clock runs ahead of the
// leader's in the clock-skew state: past the limit that closes it.
const chainClockAhead = memberClockCloseAfter + 10*time.Second

// chainInHeadroom is the proof clock of a member in the readiness margin:
// half the margin of the proof's lifetime is left, so the proof still admits
// business while readiness refuses.
func chainInHeadroom(eligibility *materialEligibility) time.Duration {
	return eligibility.ProofWindow() - eligibility.ReadinessMargin()/2
}

// expiredCertificate is a member certificate from the chain's authority that
// ran out an hour ago, as a joined member's does when no renewal succeeded.
func expiredCertificate(t *testing.T, authority *forwardCluster, name string, serial int64) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: time.Now().Add(-time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, template, authority.ca, &key.PublicKey, authority.caKey)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// awaitChainState waits until member 1 has judged what its state is judged
// on: the route to leader 2 down (two probes in a row get no answer, about
// two probe intervals after it observes the leader, ADR 0106), or its clock
// closed (a median of at least three probes, ADR 0109 decision 12).
func (c *chainCluster) awaitChainState(t *testing.T, state string) {
	t.Helper()
	forward := c.member(1).runtime.forward
	var judged func() bool
	switch state {
	case stateForwardUnreachable, stateCertificateExpired:
		judged = func() bool { return forward.leaderUnreachable(2) }
	case stateClockSkew:
		judged = func() bool { return forward.clock.Load().closed() }
	default:
		return
	}
	deadline := time.Now().Add(20 * time.Second)
	for !judged() {
		if time.Now().After(deadline) {
			t.Fatalf("member 1 never judged itself %s", state)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A closed member's gate reads the member route its generations serve on:
// with business otherwise open, the upgrade progress it answers says
// business is not open while the route to the leader is judged down, and
// open again once the route is up (GWKS-674). The clock verdict is covered
// through the whole chain by TestMemberOuterChainContract.
func TestClosedMemberGateFollowsItsMemberRoute(t *testing.T) {
	runtime := &memberRuntime{member: closedMember{cfg: Config{DataDir: t.TempDir()}}, refusals: newBusinessRefusals(), route: &memberRoute{}}
	a := newWaitingClosedMemberApp(runtime, nil)
	gate := a.businessHTTP
	eligibility := newMaterialEligibility(time.Now, func(context.Context) (bool, error) { return true, nil }, time.Hour)
	if ready, err := eligibility.Reprove(context.Background()); err != nil || !ready {
		t.Fatalf("material proof: %t %v", ready, err)
	}
	gate.setMaterialEligibility(eligibility)
	gate.setBusinessHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	if !gate.businessOpen() {
		t.Fatal("business is not open on a closed member with a proof, a generation and no member route yet")
	}
	forward := routedForward(t, 2, closedPort(t))
	runtime.route.current.Store(forward)
	if !gate.businessOpen() {
		t.Fatal("business is not open while the route to the leader is up")
	}
	forward.reach.Store(&memberReach{leader: 2, down: true})
	if gate.businessOpen() {
		t.Fatal("business is open while the route to the leader is judged down")
	}
	forward.reach.Store(&memberReach{leader: 2})
	if !gate.businessOpen() {
		t.Fatal("business stays closed after the route to the leader is up again")
	}
}
