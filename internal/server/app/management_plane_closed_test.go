//go:build linux && dqlite

package app

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/clustergeneration"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/testenv/testport"
)

func TestMemberRuntimeManagementClosureRules(t *testing.T) {
	elig := newMaterialEligibility(nil, nil, time.Second)
	watch := clustergeneration.New("cluster-1", 1, nil)
	clock := new(memberClockVerdict)
	runtime := &memberRuntime{
		clusterGeneration: watch,
		clock:             clock,
		eligibility:       func() *materialEligibility { return elig },
	}

	// Open initially (proof_missing does not close management plane).
	if r := runtime.managementClosure(); r != nil {
		t.Fatalf("proof_missing closed management plane: %v", r)
	}

	// Non-closing causes: proof expired, origin registered, proof stopped, proof failed.
	for _, cause := range []admissionCloseCause{closeProofExpired, closeOriginRegistered, closeProofFailed, closeProofCanceled} {
		elig.Invalidate(cause)
		if r := runtime.managementClosure(); r != nil {
			t.Fatalf("cause %s closed management plane: %v", cause, r)
		}
	}

	// Closing causes: membership reasons and own trust-root negative verdicts.
	for _, cause := range []admissionCloseCause{
		closeWriterRefused, closeTransportRefused, closeMemberAbsent,
		closeMaterialCheck, closeMaterialStartup, closeMaterialProbe, closeMaterialPass, closeOwnOriginChanged,
	} {
		e := newMaterialEligibility(nil, nil, time.Second)
		runtime.eligibility = func() *materialEligibility { return e }
		e.Invalidate(cause)
		r := runtime.managementClosure()
		if r == nil || r.Code() != api.ErrorClusterUnavailable || r.Params()["reason"] != string(cause) {
			t.Fatalf("cause %s: got %v, want CLUSTER_UNAVAILABLE(reason=%s)", cause, r, cause)
		}
	}
	runtime.eligibility = func() *materialEligibility { return elig }

	// Clock skew closes management plane with CLUSTER_CLOCK_SKEW (retryable).
	clock.Store(&memberClock{level: memberClockClosed, offset: 45 * time.Second, leader: 2})
	if r := runtime.managementClosure(); r == nil || r.Code() != api.ErrorClusterClockSkew || !r.Retry() {
		t.Fatalf("clock skew: got %v, want retryable CLUSTER_CLOCK_SKEW", r)
	}

	// Superseded takes precedence over clock skew and is persistent (not retryable).
	watch.NoteStored(1)
	watch.Observe("peer-b", "cluster-1", 2)
	if r := runtime.managementClosure(); r == nil || r.Code() != messages.ErrorClusterDataSuperseded || r.Retry() {
		t.Fatalf("superseded: got %v, want persistent CLUSTER_DATA_SUPERSEDED", r)
	}
}

func TestContinuousRequestsAcrossEnrollmentSwapsSeeZeroConnectionErrors(t *testing.T) {
	f := newClosedFactsTLSFixture(t)
	f.bundle.info.ListenAddress = testport.Address(t)
	server := f.start(t)
	t.Cleanup(func() {
		_ = server.Close(t.Context())
	})
	a := newWaitingClosedMemberApp(&memberRuntime{member: closedMember{cfg: Config{Addr: "127.0.0.1:0"}}}, f.session)
	a.enrollment = server

	stop := make(chan struct{})
	var connErrors atomic.Int64
	var okCount atomic.Int64
	var wg sync.WaitGroup
	client := f.client(t, &f.requesterPair)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			resp, _, err := closedFactsRouteRequest(t, client, server, http.MethodPost, enrollment.ClusterQuorumFactsPath, closedFactsRouteBody)
			if err != nil {
				connErrors.Add(1)
				continue
			}
			if resp.StatusCode == http.StatusOK {
				okCount.Add(1)
			}
		}
	}()

	// Perform multiple swaps (facts -> closed materials -> rebuilt lifecycle).
	for range 5 {
		handler, err := closedQuorumFactsHandler(f.bundle, f.session, server.materialRequests, nil)
		if err != nil {
			t.Fatal(err)
		}
		router := chi.NewRouter()
		router.Post(enrollment.ClusterQuorumFactsPath, handler)
		prepared, err := newEnrollmentServer(f.bundle.info.ListenAddress, router, f.bundle.tls, nil)
		if err != nil {
			t.Fatal(err)
		}
		prepared.materialRequests = server.materialRequests
		prepared.materialReceiver, err = newMaterialReceiver(t.TempDir(), 7)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.replaceClosedEnrollment(t.Context(), prepared); err != nil {
			t.Fatal(err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
	if got := connErrors.Load(); got != 0 {
		t.Fatalf("continuous requests across enrollment swaps saw %d connection errors (want 0)", got)
	}
	if okCount.Load() == 0 {
		t.Fatal("expected at least one successful request during continuous swap test")
	}
}
