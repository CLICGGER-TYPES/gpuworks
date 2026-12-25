//go:build linux && dqlite

package app_test

import (
	"context"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// TestQA1090RealJoinAcrossSourceRestart reproduces reopened GWKS-1090 on real
// gpuworks-dqlite cluster members:
//
//  1. Source member stops (ECONNREFUSED).
//  2. Source member restarts and opens its pre-classification closed-facts
//     enrollment listener with RequireAndVerifyClientCert (while waiting for
//     quorum to finish database classification). Direct un-certed probes MUST
//     still be rejected with TLS 1.3 alert certificate_required.
//  3. Concurrently across phases 1 -> 2 -> 3, both an un-enrolled first-time
//     joiner (no client cert yet, calling ReceiveClusterMaterials with a valid
//     invitation token) and an already-enrolled joiner (has client cert,
//     calling ReceiveClusterTransportPolicy) retry automatically instead of
//     terminating immediately on ECONNREFUSED / tls: certificate required /
//     503, and both succeed once quorum forms and the source member swaps its
//     enrollment listener live to VerifyClientCertIfGiven + management router.
func TestQA1090RealJoinAcrossSourceRestart(t *testing.T) {
	requireServedDatabaseHelper(t)

	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	start, end := testenv.ReserveEnginePorts(t)
	ports := proto.PortRange{Start: start, End: end}
	seed := newServedMember(t, "seed", ports)
	b := newServedMember(t, "b", ports)
	c := newServedMember(t, "c", ports)
	enrolledJoiner := newServedMember(t, "enrolled-joiner", ports)
	freshJoiner := newServedMember(t, "fresh-joiner", ports)

	seed.seed(t)
	formServedCluster(t, seed, b, c)

	// Prepare valid invitations on source member b for both joiners.
	enrolledInv := b.invite(t, enrolledJoiner)
	enrolledTarget := app.ClusterJoinTarget{
		ClusterID:        enrolledInv.ClusterID,
		CAFingerprint:    enrolledInv.CAFingerprint,
		Protocol:         enrolledInv.Protocol,
		EnrollmentURL:    enrolledInv.EnrollmentURL,
		EnrollmentOrigin: "https://" + enrolledJoiner.enroll,
		EnrollmentListen: enrolledJoiner.enroll,
		Address:          enrolledJoiner.database,
	}
	prepCtx, prepCancel := context.WithTimeout(t.Context(), time.Minute)
	defer prepCancel()
	if _, err := app.PrepareClusterJoin(prepCtx, enrolledJoiner.cfg, enrolledTarget); err != nil {
		t.Fatalf("prepare enrolled joiner: %v", err)
	}
	if _, err := app.ReceiveClusterMaterials(prepCtx, enrolledJoiner.cfg, enrolledTarget, enrolledInv.Token); err != nil {
		t.Fatalf("pre-enroll joiner materials: %v", err)
	}

	freshInv := b.invite(t, freshJoiner)
	freshTarget := app.ClusterJoinTarget{
		ClusterID:        freshInv.ClusterID,
		CAFingerprint:    freshInv.CAFingerprint,
		Protocol:         freshInv.Protocol,
		EnrollmentURL:    freshInv.EnrollmentURL,
		EnrollmentOrigin: "https://" + freshJoiner.enroll,
		EnrollmentListen: freshJoiner.enroll,
		Address:          freshJoiner.database,
	}
	if _, err := app.PrepareClusterJoin(prepCtx, freshJoiner.cfg, freshTarget); err != nil {
		t.Fatalf("prepare fresh joiner: %v", err)
	}

	// Stop seed first while b and c hold majority, then stop c and b so that
	// restarting only b deterministically holds b in its pre-classification
	// closed-facts window (RequireAndVerifyClientCert).
	seed.stop(t)
	c.stop(t)
	b.stop(t)

	joinCtx, joinCancel := context.WithTimeout(t.Context(), 2*time.Minute)
	var joinWG sync.WaitGroup
	t.Cleanup(func() {
		joinCancel()
		joinWG.Wait()
	})

	freshErr := make(chan error, 1)
	enrolledErr := make(chan error, 1)
	joinWG.Go(func() {
		_, err := app.ReceiveClusterMaterials(joinCtx, freshJoiner.cfg, freshTarget, freshInv.Token)
		freshErr <- err
	})
	joinWG.Go(func() {
		enrolledErr <- app.ReceiveClusterTransportPolicy(joinCtx, enrolledJoiner.cfg, enrolledTarget)
	})

	// Let both joiners observe ECONNREFUSED while b is down.
	time.Sleep(250 * time.Millisecond)
	select {
	case err := <-freshErr:
		t.Fatalf("un-enrolled joiner aborted during ECONNREFUSED phase: %v", err)
	case err := <-enrolledErr:
		t.Fatalf("enrolled joiner aborted during ECONNREFUSED phase: %v", err)
	default:
	}

	// Phase 2: Start only b. Without quorum, b opens its closed-facts
	// enrollment listener (RequireAndVerifyClientCert) and waits in database
	// classification.
	b.run(t)

	// Verify with a direct un-certed TLS 1.3 probe that b's closed-facts
	// listener is up and STILL strictly enforces RequireAndVerifyClientCert
	// (returning tls: certificate required).
	probeHost, _, err := net.SplitHostPort(b.enroll)
	if err != nil {
		t.Fatalf("split enrollment host/port %q: %v", b.enroll, err)
	}
	probeTLS, err := identity.EnrollmentTLSConfig(freshInv.ClusterID, freshInv.CAFingerprint, probeHost)
	if err != nil {
		t.Fatalf("probe TLS config: %v", err)
	}
	probeClient := &http.Client{
		Transport: &http.Transport{TLSClientConfig: probeTLS, DisableKeepAlives: true},
		Timeout:   2 * time.Second,
	}
	t.Cleanup(probeClient.CloseIdleConnections)

	servedEventually(t, "source member b closed-facts listener enforcing certificate_required", 30*time.Second, func() bool {
		req, _ := http.NewRequest(http.MethodPost, freshInv.EnrollmentURL, nil)
		resp, err := probeClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		return err != nil && strings.Contains(err.Error(), "tls: certificate required")
	})

	// Hold b in the pre-classification closed-facts window long enough for
	// multiple retry rounds and verify neither joiner aborts prematurely.
	time.Sleep(500 * time.Millisecond)
	select {
	case err := <-freshErr:
		t.Fatalf("un-enrolled joiner aborted during closed-facts certificate_required window: %v", err)
	case err := <-enrolledErr:
		t.Fatalf("enrolled joiner aborted during closed-facts 503 window: %v", err)
	default:
	}

	// Phase 3: Restore quorum by starting seed; b finishes database
	// classification and swaps its enrollment listener live to
	// VerifyClientCertIfGiven + management router without reopening the socket.
	seed.run(t)

	select {
	case err := <-freshErr:
		if err != nil {
			t.Fatalf("un-enrolled first-time joiner failed to auto-recover across source restart: %v", err)
		}
	case <-time.After(2 * time.Minute):
		t.Fatal("timed out waiting for un-enrolled first-time joiner to succeed")
	}

	select {
	case err := <-enrolledErr:
		if err != nil {
			t.Fatalf("already-enrolled joiner failed to auto-recover across source restart: %v", err)
		}
	case <-time.After(2 * time.Minute):
		t.Fatal("timed out waiting for already-enrolled joiner to succeed")
	}
}
