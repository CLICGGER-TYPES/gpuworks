package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	networkTestMissing    = `{"code":"NETWORK_NOT_FOUND","error":"network not found"}`
	networkTestUnreadable = `{"code":"INTERNAL_ERROR","error":"injected read failure"}`
	networkTestPatterns   = `{"code":"NETWORK_TEST_PATTERN_INVALID","error":"test pattern must be mesh or ring","params":{"pattern":"star"}}`
)

// networkTestRoutes are the two routes that judge a test request; every
// refusal but the store's own is the same on both.
var networkTestRoutes = []string{"/tests", "/tests/estimate"}

// networkTestAnswersFixture has two networks: 1 carries storage sync and
// resolves to nodes a and b, 2 carries serving only. Node c is on neither.
func networkTestAnswersFixture(t *testing.T) *networkAPI {
	t.Helper()
	n := newNetworkAPI(t)
	for uuid, rack := range map[string]string{"a": "r1", "b": "r1", "c": "r2"} {
		if _, err := n.store.RegisterNode(uuid, store.HashToken(uuid), uuid); err != nil {
			t.Fatal(err)
		}
		if _, err := n.store.SetNodeLabels(uuid, map[string]string{"rack": rack}); err != nil {
			t.Fatal(err)
		}
	}
	n.expect(n.admin, http.MethodPost, "/api/v1/networks", `{"name":"lan","roles":["storage_sync"],"type":"host_ethernet","cidr":"10.30.0.0/16"}`, http.StatusCreated)
	n.expect(n.admin, http.MethodPost, "/api/v1/networks", `{"name":"svc","roles":["serving"],"type":"host_ethernet"}`, http.StatusCreated)
	n.expect(n.admin, http.MethodPost, "/api/v1/networks/1/attachments", `{"label_key":"rack","label_value":"r1"}`, http.StatusCreated)
	return n
}

func (n *networkAPI) wantAnswer(path, body string, status int, answer string) {
	n.t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+n.admin)
	rec := httptest.NewRecorder()
	n.router.ServeHTTP(rec, req)
	if rec.Code != status || strings.TrimSpace(rec.Body.String()) != answer {
		n.t.Fatalf("POST %s %s = %d %s\nwant %d %s", path, body, rec.Code, rec.Body, status, answer)
	}
}

func (n *networkAPI) wantNoTestRun() {
	n.t.Helper()
	var runs int64
	if err := n.store.DB().Model(&store.NetworkTestRun{}).Count(&runs).Error; err != nil {
		n.t.Fatal(err)
	}
	if runs != 0 {
		n.t.Fatalf("%d test runs were recorded, want none", runs)
	}
}

// Each request is wrong in every way after the one it is refused for, so the
// answers pin the order of the checks: the body, the network, whether it can
// be tested, the kind, the pattern, the nodes, how many they are, and the
// duration.
func TestNetworkTestRefusalAnswers(t *testing.T) {
	n := networkTestAnswersFixture(t)
	for _, tc := range []struct {
		name, network, body string
		status              int
		answer              string
	}{
		{"no such network", "9", `{"kind":"iperf","pattern":"star"}`, 404, networkTestMissing},
		{"an id that is no number", "lan", `{"scope":"all"}`, 404, networkTestMissing},
		{"zero spelled otherwise is not the management network", "00", `{"scope":"all"}`, 404, networkTestMissing},
		{"a serving network", "2", `{"kind":"iperf","pattern":"star"}`, 400,
			`{"code":"NETWORK_TEST_UNSUPPORTED","error":"only storage-sync and compute networks can be tested"}`},
		{"an unknown kind", "1", `{"kind":" iperf ","pattern":"star"}`, 400,
			`{"code":"NETWORK_TEST_KIND_INVALID","error":"test kind must be tcp, rdma_tool, card_ping or card_matrix","params":{"kind":"iperf"}}`},
		{"RDMA on Ethernet", "1", `{"kind":"rdma_tool","pattern":"star"}`, 400,
			`{"code":"NETWORK_TEST_KIND_INVALID","error":"rdma_tool tests need an RDMA network","params":{"kind":"rdma_tool"}}`},
		{"cards on Ethernet", "1", `{"kind":"card_ping","pattern":"star"}`, 400,
			`{"code":"NETWORK_TEST_KIND_INVALID","error":"card tests need an accelerator network","params":{"kind":"card_ping"}}`},
		{"cards on the management network", "0", `{"kind":"card_matrix","pattern":"star"}`, 400,
			`{"code":"NETWORK_TEST_KIND_INVALID","error":"card tests need an accelerator network","params":{"kind":"card_matrix"}}`},
		{"an unknown pattern", "1", `{"pattern":" star ","scope":"everything"}`, 400, networkTestPatterns},
		{"an unknown scope", "1", `{"scope":"everything","seconds":11}`, 400,
			`{"code":"NETWORK_TEST_SCOPE_INVALID","error":"scope must be all, nodes or label"}`},
		{"a scope is taken as written", "1", `{"scope":" all ","seconds":11}`, 400,
			`{"code":"NETWORK_TEST_SCOPE_INVALID","error":"scope must be all, nodes or label"}`},
		{"a label without a key", "1", `{"scope":"label","label_key":" ","label_value":"r1","seconds":11}`, 400,
			`{"code":"NETWORK_TEST_SCOPE_INVALID","error":"label scope needs a label key"}`},
		{"the first node not on the network", "1", `{"scope":"nodes","node_uuids":["a"," c ","zzz"],"seconds":11}`, 400,
			`{"code":"NETWORK_TEST_NODE_INVALID","error":"node is not on this network","params":{"node":"c"}}`},
		{"one node named twice", "1", `{"scope":"nodes","node_uuids":["a"," a "],"seconds":11}`, 400,
			`{"code":"NETWORK_TEST_NODE_COUNT","error":"a mesh network test needs 2 to 128 nodes on the network","params":{"count":1,"maximum":128,"minimum":2}}`},
		{"a ring of no nodes", "1", `{"scope":"label","label_key":"rack","label_value":"r2","pattern":"ring","seconds":11}`, 400,
			`{"code":"NETWORK_TEST_NODE_COUNT","error":"a ring network test needs 2 to 1024 nodes on the network","params":{"count":0,"maximum":1024,"minimum":2}}`},
		{"too long", "1", `{"scope":"all","seconds":11}`, 400,
			`{"code":"PREFLIGHT_DURATION_INVALID","error":"bandwidth duration must be between 1 and 10 seconds","params":{"maximum":10,"minimum":1}}`},
		{"a negative duration without bandwidth", "1", `{"scope":"all","bandwidth":false,"seconds":-1}`, 400,
			`{"code":"PREFLIGHT_DURATION_INVALID","error":"bandwidth duration must be between 1 and 10 seconds","params":{"maximum":10,"minimum":1}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, route := range networkTestRoutes {
				at := *n
				at.t = t
				at.wantAnswer("/api/v1/networks/"+tc.network+route, tc.body, tc.status, tc.answer)
			}
		})
	}
	// The body is read before the network is looked for.
	for _, route := range networkTestRoutes {
		n.expect(n.admin, http.MethodPost, "/api/v1/networks/9"+route, `{"scope":`, http.StatusBadRequest)
	}
	n.wantNoTestRun()
}

// A mesh takes 128 nodes and a ring more; what bounds a card test besides is
// its rounds, and it has no duration to be wrong about.
func TestNetworkTestSizeAnswers(t *testing.T) {
	t.Run("nodes", func(t *testing.T) {
		n := newNetworkAPI(t)
		tests := fillAcceleratorNetwork(t, n, 129, 1)
		for _, kind := range []string{"tcp", "card_ping"} {
			for _, route := range []string{"", "/estimate"} {
				n.wantAnswer(tests+route, `{"scope":"all","kind":"`+kind+`","seconds":11}`, http.StatusBadRequest,
					`{"code":"NETWORK_TEST_NODE_COUNT","error":"a mesh network test needs 2 to 128 nodes on the network","params":{"count":129,"maximum":128,"minimum":2}}`)
			}
		}
		n.wantAnswer(tests+"/estimate", `{"scope":"all","pattern":"ring"}`, http.StatusOK,
			`{"kind":"tcp","pattern":"ring","node_count":129,"pair_count":129}`)
		n.wantNoTestRun()
	})
	t.Run("rounds", func(t *testing.T) {
		n := newNetworkAPI(t)
		tests := fillAcceleratorNetwork(t, n, 60, 8)
		for _, route := range []string{"", "/estimate"} {
			n.wantAnswer(tests+route, `{"scope":"all","kind":"card_matrix","seconds":11}`, http.StatusBadRequest,
				`{"code":"NETWORK_TEST_TOO_LONG","error":"this test takes 240 rounds, up to 720 seconds; the limit is 600 seconds","params":{"maximum":600,"rounds":240,"seconds":720}}`)
		}
		n.wantNoTestRun()
		n.expect(n.admin, http.MethodPost, tests, `{"scope":"all","kind":"card_ping","bandwidth":true,"seconds":11}`, http.StatusAccepted)
		run, err := n.store.LatestNetworkTestRun(1)
		if err != nil {
			t.Fatal(err)
		}
		if run.Bandwidth || run.Seconds != 0 || run.Kind != "card_ping" || run.Pattern != "mesh" {
			t.Fatalf("stored card run = %+v, want no bandwidth and no duration", run)
		}
	})
}

// What is recorded is the request as it was read: trimmed, each node once and
// in order, with the defaults filled in.
func TestNetworkTestRecordsTheRequestAsRead(t *testing.T) {
	n := networkTestAnswersFixture(t)
	for _, tc := range []struct {
		body string
		want store.NetworkTestRun
	}{
		{`{"scope":"nodes","node_uuids":["b"," a ","b"]}`,
			store.NetworkTestRun{Kind: "tcp", Pattern: "mesh", Scope: "nodes", Bandwidth: true, Seconds: 3}},
		{`{"kind":" tcp ","pattern":" ring ","scope":"label","label_key":" rack ","label_value":" r1 ","seconds":10}`,
			store.NetworkTestRun{Kind: "tcp", Pattern: "ring", Scope: "label", LabelKey: "rack", LabelValue: "r1", Bandwidth: true, Seconds: 10}},
		{`{"scope":"all","bandwidth":false,"seconds":1,"label_key":"rack"}`,
			store.NetworkTestRun{Kind: "tcp", Pattern: "mesh", Scope: "all", Seconds: 1}},
	} {
		n.expect(n.admin, http.MethodPost, "/api/v1/networks/1/tests", tc.body, http.StatusAccepted)
		run, err := n.store.LatestNetworkTestRun(1)
		if err != nil {
			t.Fatal(err)
		}
		want := tc.want
		want.ID, want.NetworkID, want.Status, want.StartedAt = run.ID, 1, store.NetworkTestRunning, run.StartedAt
		want.Nodes, want.NodeCount = `["a","b"]`, 2
		if *run != want {
			t.Fatalf("%s stored %+v\nwant %+v", tc.body, *run, want)
		}
		// Only the start is refused while a test runs: an estimate asks
		// nothing of the nodes.
		n.wantAnswer("/api/v1/networks/1/tests", `{"scope":"all"}`, http.StatusConflict,
			`{"code":"NETWORK_TEST_RUNNING","error":"a test of this network is already running"}`)
		n.wantAnswer("/api/v1/networks/1/tests/estimate", `{"scope":"all"}`, http.StatusOK,
			`{"kind":"tcp","pattern":"mesh","node_count":2,"pair_count":2}`)
		if err := n.store.AbandonNetworkTestRun(run.ID); err != nil {
			t.Fatal(err)
		}
	}
}

// failNetworkReads returns a function that makes the nth read of the
// networks from now on fail with err.
func failNetworkReads(t *testing.T, st *store.Store) func(nth int, err error) {
	t.Helper()
	const name = "test:network_read_failure"
	left, failure := 0, error(nil)
	if err := st.DB().Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		if left == 0 || tx.Statement.Table != "networks" {
			return
		}
		if left--; left == 0 {
			_ = tx.AddError(failure)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DB().Callback().Query().Remove(name) })
	return func(nth int, err error) { left, failure = nth, err }
}

// A request reads the networks when it loads their state and again when it
// resolves the nodes on the tested one; the start reads the network a third
// time as it records the run.
func TestNetworkTestStoreFailures(t *testing.T) {
	n := networkTestAnswersFixture(t)
	h := &apiHandlers{d: Deps{Store: n.store}}
	fail := failNetworkReads(t, n.store)
	unreadable := errors.New("injected read failure")
	want := func(handler http.HandlerFunc, id uint, body string, status int, answer string) {
		t.Helper()
		rec := pdOpsRequest(handler, http.MethodPost, id, body)
		if rec.Code != status || strings.TrimSpace(rec.Body.String()) != answer {
			t.Fatalf("network %d %s = %d %s\nwant %d %s", id, body, rec.Code, rec.Body, status, answer)
		}
		fail(0, nil)
	}
	for _, handler := range []http.HandlerFunc{h.startNetworkTest, h.estimateNetworkTest} {
		fail(1, unreadable)
		want(handler, 9, `{"scope":"all"}`, http.StatusInternalServerError, networkTestUnreadable)
		fail(2, unreadable)
		want(handler, 1, `{"scope":"everything"}`, http.StatusInternalServerError, networkTestUnreadable)
		fail(2, unreadable)
		want(handler, 1, `{"pattern":"star"}`, http.StatusBadRequest, networkTestPatterns)
	}
	fail(3, unreadable)
	want(h.startNetworkTest, 1, `{"scope":"all"}`, http.StatusInternalServerError, networkTestUnreadable)
	// The network was deleted after the request was judged.
	fail(3, gorm.ErrRecordNotFound)
	want(h.startNetworkTest, 1, `{"scope":"all"}`, http.StatusNotFound, networkTestMissing)

	const name = "test:network_test_insert_failure"
	if err := n.store.DB().Callback().Create().Before("gorm:create").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == "network_test_runs" {
			_ = tx.AddError(errors.New("injected insert failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.store.DB().Callback().Create().Remove(name) })
	want(h.startNetworkTest, 1, `{"scope":"all"}`, http.StatusInternalServerError, `{"code":"INTERNAL_ERROR","error":"injected insert failure"}`)
	n.wantNoTestRun()
}

// A row stored before kinds and patterns existed reads as a TCP mesh; its
// names fall back to the UUID of a node that is gone.
func TestNetworkTestHistoricalRunAnswer(t *testing.T) {
	run := networkTestDTO(&store.NetworkTestRun{
		ID: 7, Status: "done", Scope: "all", Nodes: `["a","b"]`, NodeCount: 2, PairCount: 5, PassedCount: 1,
		Pairs: `[{"source_uuid":"a","target_uuid":"b","target":"10.0.0.2:4000","reachable":true,"rtt_ms_p50":0.2},` +
			`{"source_uuid":"b","target_uuid":"a","code":"offline","side":"target","error":"node is offline"}]`,
	}, map[uint]store.Node{1: {ID: 1, UUID: "a", Name: "gpu-a"}})
	encoded, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"id":7,"status":"done","kind":"tcp","pattern":"mesh","scope":"all","bandwidth":false,"node_count":2,"pair_count":5,"passed_count":1,` +
		`"partial_count":0,"failed_count":1,"rail_count":0,"rail_passed_count":0,"node_uuids":["a","b"],"pairs":[` +
		`{"source_uuid":"a","source_name":"gpu-a","target_uuid":"b","target_name":"b","target":"10.0.0.2:4000","status":"passed","passed":true,"reachable":true,"rtt_ms_p50":0.2,"rtt_ms_p99":0,"gbps":0},` +
		`{"source_uuid":"b","source_name":"b","target_uuid":"a","target_name":"gpu-a","status":"failed","passed":false,"reachable":false,"rtt_ms_p50":0,"rtt_ms_p99":0,"gbps":0,"code":"offline","side":"target","error":"node is offline"}],` +
		`"started_at":"0001-01-01T00:00:00Z"}`
	if string(encoded) != want {
		t.Fatalf("run = %s\nwant  %s", encoded, want)
	}
}

// A running run tells the pairs it will probe, a finished one those it
// stored; the shape of a card run is read only once it has ended.
func TestNetworkTestRunCounts(t *testing.T) {
	const cards = `[{"reachable":true,"rails":[{"rail":"npu0","target_rail":"npu0","reachable":true},{"rail":"npu1","code":"no_peer_rail"}]}]`
	for _, tc := range []struct {
		status, kind, pattern, pairs string
		wantPairs, wantRails         int
		wantShape                    string
	}{
		{"running", "", "", "", 12, 0, ""},
		{"running", "tcp", "ring", "", 4, 0, ""},
		{"running", "card_ping", "", cards, 6, 1, ""},
		{"done", "card_ping", "mesh", cards, 1, 1, "full"},
		{"interrupted", "card_matrix", "mesh", cards, 1, 1, "full"},
		{"interrupted", "card_matrix", "mesh", "", 1, 0, ""},
		{"interrupted", "tcp", "mesh", "", 1, 0, ""},
	} {
		t.Run(fmt.Sprintf("%s %s %s", tc.status, tc.kind, tc.pattern), func(t *testing.T) {
			run := networkTestDTO(&store.NetworkTestRun{Status: tc.status, Kind: tc.kind, Pattern: tc.pattern, NodeCount: 4, PairCount: 1, Pairs: tc.pairs}, nil)
			if run.PairCount != tc.wantPairs || run.RailCount != tc.wantRails || run.RailPassedCount != tc.wantRails || run.CardShape != tc.wantShape {
				t.Fatalf("pairs %d, rails %d/%d, shape %q; want %d, %d, %q", run.PairCount, run.RailPassedCount, run.RailCount, run.CardShape, tc.wantPairs, tc.wantRails, tc.wantShape)
			}
		})
	}
}

// Any pair that moved data sets the rate the others are compared with, a
// failed one does not, and a run that measured no bandwidth compares nothing.
func TestNetworkTestSlowPairAnswers(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		bandwidth  bool
		pairs      string
		wantSlow   []bool
	}{
		{"a partial pair is the fastest", "rdma_tool", true, `[{"reachable":true,"rails":[{"gbps":200},{"code":"no_peer_rail"}]},{"reachable":true,"rails":[{"gbps":10}]}]`, []bool{false, true}},
		{"a failed pair is not", "tcp", true, `[{"reachable":true,"gbps":1000,"code":"bandwidth_failed"},{"reachable":true,"gbps":10},{"reachable":true,"gbps":5}]`, []bool{false, false, false}},
		{"no bandwidth", "tcp", false, `[{"reachable":true,"gbps":1000},{"reachable":true,"gbps":1}]`, []bool{false, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := networkTestDTO(&store.NetworkTestRun{Status: "done", Kind: tc.kind, Bandwidth: tc.bandwidth, Pairs: tc.pairs}, nil)
			if len(run.Pairs) != len(tc.wantSlow) {
				t.Fatalf("%d pairs, want %d", len(run.Pairs), len(tc.wantSlow))
			}
			for i, pair := range run.Pairs {
				if pair.Slow != tc.wantSlow[i] {
					t.Fatalf("pair %d slow = %t, want %t", i, pair.Slow, tc.wantSlow[i])
				}
			}
		})
	}
}
