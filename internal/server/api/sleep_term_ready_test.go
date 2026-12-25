package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/lifecycle"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// GWKS-1097 regression: on a regained cluster leader whose controller has not
// yet started its new leadership term and cleared wake sightings, API sleep
// (deployment & instance) and yielding-wake paths must wait for BeginTerm
// (bounded) and return a retryable 503 SLEEP_TERM_NOT_READY if it does not
// arrive in time — never reading a stale sighting (>1h old) to cross a fresh
// wake whose timeline entry was pushed off the 50-row page. Once BeginTerm
// runs, the waiting request proceeds with cleared sightings and holds the
// waking instance back (409 SLEEP_WAKE_IN_FLIGHT). Single-node servers are
// unaffected.
func TestRegainedLeaderAPISleepWaitsForTermResetBeforeCrossingFreshWake(t *testing.T) {
	origWait := sleepTermReadyWait
	sleepTermReadyWait = 120 * time.Millisecond
	t.Cleanup(func() { sleepTermReadyWait = origWait })

	st, err := store.Open(memdb.DSN(t, "sleep-term-ready-gwks-1097"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	node, err := st.RegisterNode("term-node", store.HashToken("t"), "term-node")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateNodeStatus(node.UUID, proto.NodeStatus{
		GPUs: []proto.GPUInfo{{Index: 0, UUID: "GPU-0", Name: "L40S", MemoryTotalBytes: 48 << 30, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	model, err := st.UpsertModel(&store.Model{Name: "m-24g", Source: "huggingface", SourceID: "org/m-24g-term", WeightBytes: 24 << 30, Dtype: "bfloat16"})
	if err != nil {
		t.Fatal(err)
	}
	depX, err := createDeployment(st, &store.Deployment{
		ModelID: model.ID, NodeID: node.ID, Name: "dep-x", ServedName: "dep-x",
		Engine: "vllm", Sleepable: true, State: store.DeployActive, Replicas: 1,
		YieldPolicy: yieldpolicy.TimeSlice, IdleSec: 30, MaxServeSec: 120,
		QuickParams: `{"gpu_memory_utilization":0.7}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	rawX, _ := json.Marshal(proto.InstanceDesiredState{
		UUID: "inst-x", Engine: "vllm", DesiredState: "running", Sleepable: true, DesiredSleep: 0, GPUIndexes: []int{0},
	})
	if _, err := st.CreateInstance(&store.Instance{
		UUID: "inst-x", DeploymentID: depX.ID, NodeID: node.ID, State: proto.InstRunning,
		SleepLevel: 2, GPUIndexes: "[0]", DesiredStateJSON: string(rawX),
	}); err != nil {
		t.Fatal(err)
	}
	// A second sleeping deployment on the same card to exercise wake?yield=true.
	depY, err := createDeployment(st, &store.Deployment{
		ModelID: model.ID, NodeID: node.ID, Name: "dep-y", ServedName: "dep-y",
		Engine: "vllm", Sleepable: true, State: store.DeployActive, Replicas: 1,
		YieldPolicy: yieldpolicy.TimeSlice, IdleSec: 30, MaxServeSec: 120,
		QuickParams: `{"gpu_memory_utilization":0.7}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	rawY, _ := json.Marshal(proto.InstanceDesiredState{
		UUID: "inst-y", Engine: "vllm", DesiredState: "running", Sleepable: true, DesiredSleep: 2, GPUIndexes: []int{0},
	})
	if _, err := st.CreateInstance(&store.Instance{
		UUID: "inst-y", DeploymentID: depY.ID, NodeID: node.ID, State: proto.InstRunning,
		SleepLevel: 2, GPUIndexes: "[0]", DesiredStateJSON: string(rawY),
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate inst-x having a fresh wake whose timeline entry was pushed off
	// the 50-row page by newer wake records of other replicas.
	now := time.Now().UTC()
	if err := st.DB().Create(&store.InstanceEvent{
		DeploymentID: depX.ID, Kind: store.EventKindLifecycle,
		Code: store.EventWakeOrdered, Data: `{"instances":["inst-x"]}`, CreatedAt: now.Add(-time.Minute),
	}).Error; err != nil {
		t.Fatal(err)
	}
	for i := range 55 {
		if err := st.DB().Create(&store.InstanceEvent{
			DeploymentID: depX.ID, Kind: store.EventKindLifecycle,
			Code: store.EventWakeOrdered, Data: fmt.Sprintf(`{"instances":["other-%d"]}`, i), CreatedAt: now.Add(-time.Second),
		}).Error; err != nil {
			t.Fatal(err)
		}
	}

	signer, err := auth.NewTokenSigner("sleep-term-ready", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := managementSessionTestToken(t, st, signer, auth.Claims{Username: "admin", Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}

	// Cluster member Orders: RequireTerm() enabled, stale sighting >1h old
	// still present before controller starts its new term.
	orders := &lifecycle.Orders{}
	orders.RequireTerm()
	orders.Sightings().Ordered(depX.ID, "inst-x", now.Add(-2*time.Hour))

	router := Router(Deps{Store: st, AuthSigner: signer, Orders: orders})
	post := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("Authorization", "Bearer "+admin)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// Case 1: Controller term does NOT start within sleepTermReadyWait ->
	// deployment sleep, instance sleep, deployment yielding wake, and instance
	// yielding wake all return retryable 503 SLEEP_TERM_NOT_READY with an
	// opened empty write ledger (nothing written) and do NOT cross inst-x.
	watch := watchLedgers(t)
	for _, path := range []string{
		fmt.Sprintf("/api/v1/deployments/%d/sleep?level=2", depX.ID),
		"/api/v1/instances/inst-x/sleep?level=2",
		fmt.Sprintf("/api/v1/deployments/%d/wake?yield=true", depY.ID),
		"/api/v1/instances/inst-y/wake?yield=true",
	} {
		watch.reset()
		rec := post(path)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("POST %s before BeginTerm = %d %s, want 503", path, rec.Code, rec.Body)
		}
		if rec.Header().Get("Retry-After") == "" {
			t.Fatalf("POST %s missing Retry-After header", path)
		}
		var body struct {
			Code  string `json:"code"`
			Retry bool   `json:"retry"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode %s body: %v", path, err)
		}
		if body.Code != messages.ErrorSleepTermNotReady || !body.Retry {
			t.Fatalf("POST %s body = %+v, want code=%s retry=true", path, body, messages.ErrorSleepTermNotReady)
		}
		if opened, _, _, inside, _ := watch.seen(); opened != 1 || len(inside) != 0 {
			t.Fatalf("POST %s ledger: opened=%d inside=%v, want 1/empty", path, opened, inside)
		}
		instX, _ := st.InstanceByUUID("inst-x")
		if instX.SleepIntent() != 0 {
			t.Fatalf("POST %s crossed inst-x wake while term was not ready: intent=%d", path, instX.SleepIntent())
		}
	}

	// Case 2: Controller term starts partway through the wait (BeginTerm
	// clears the stale >1h sighting and opens the gate) -> the waiting sleep
	// request proceeds and refuses with 409 SLEEP_WAKE_IN_FLIGHT instead of
	// crossing the fresh wake.
	sleepTermReadyWait = 2 * time.Second
	go func() {
		time.Sleep(40 * time.Millisecond)
		orders.BeginTerm()
	}()
	rec := post(fmt.Sprintf("/api/v1/deployments/%d/sleep?level=2", depX.ID))
	if rec.Code != http.StatusConflict {
		t.Fatalf("POST sleep once BeginTerm ran = %d %s, want 409 SLEEP_WAKE_IN_FLIGHT", rec.Code, rec.Body)
	}
	var conflict struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &conflict); err != nil {
		t.Fatal(err)
	}
	if conflict.Code != messages.ErrorSleepWakeInFlight {
		t.Fatalf("conflict code = %q, want %s", conflict.Code, messages.ErrorSleepWakeInFlight)
	}
	instX, _ := st.InstanceByUUID("inst-x")
	if instX.SleepIntent() != 0 {
		t.Fatalf("sleep crossed inst-x fresh wake after BeginTerm: intent=%d", instX.SleepIntent())
	}

	// Case 3: Single-node server (RequireTerm NOT called) works immediately
	// without BeginTerm.
	singleOrders := &lifecycle.Orders{}
	singleRouter := Router(Deps{Store: st, AuthSigner: signer, Orders: singleOrders})
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/deployments/%d/sleep?level=2", depX.ID), nil)
	req.Header.Set("Authorization", "Bearer "+admin)
	singleRec := httptest.NewRecorder()
	singleRouter.ServeHTTP(singleRec, req)
	if singleRec.Code != http.StatusConflict {
		t.Fatalf("single-node POST sleep = %d %s, want immediate 409 SLEEP_WAKE_IN_FLIGHT", singleRec.Code, singleRec.Body)
	}
}
