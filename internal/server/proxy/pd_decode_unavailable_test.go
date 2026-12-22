package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-1115: 503 PD_DECODE_UNAVAILABLE is answered only on evidence that no
// decode instance is coming: a prefill instance serves (running, awake, on a
// connected node, in neither drain) and every decode unit of the placement
// has no instance and has spent its retry budget. Anything short of that is
// an ordinary start and keeps MODEL_NOT_READY: a decode unit with no row yet
// (its node still receives the model), one between two attempts, one
// stopped and about to be started again, one starting. A serving prefill
// decides, not an offline sibling; with no prefill on a connected node the
// answer is MODEL_NODE_OFFLINE; every instance failed is
// DEPLOYMENT_START_FAILED. The served name stays in /v1/models throughout:
// the list is the names the gateway routes.
func TestPDWithoutADecodeInstanceSaysSo(t *testing.T) {
	const (
		unavailable = `{"error":{"message":"PD deployment pd has prefill instances running but its decode instances failed and are no longer retried; see the decode instances of the deployment","type":"server_error","code":"PD_DECODE_UNAVAILABLE","param":null,"params":{"model":"pd"}}}`
		notReady    = `{"error":{"message":"no reachable running instance for pd; check deployment status and node connectivity","type":"server_error","code":"MODEL_NOT_READY","param":null,"params":{"model":"pd"}}}`
		offline     = `{"error":{"message":"pd has a running instance, but its node has no live agent connection; check the node","type":"server_error","code":"MODEL_NODE_OFFLINE","param":null,"params":{"model":"pd"}}}`
		startFailed = `{"error":{"message":"deployment for pd failed to start; see the deployment list","type":"server_error","code":"DEPLOYMENT_START_FAILED","param":null,"params":{"model":"pd"}}}`
		gaveUp      = planning.UnitAttempts
		onePrefill  = `{"node_uuid":"node-pd"}`
		oneDecode   = `{"node_uuid":"node-pd"}`
		twoDecode   = `{"node_uuid":"node-pd"},{"node_uuid":"node-pd-2"}`
	)
	placement := func(prefill, decode string) string {
		return `{"pd":{"mode":"vllm-nixl","roles":{"prefill":{"units":[` + prefill + `]},"decode":{"units":[` + decode + `]}}}}`
	}
	for _, tc := range []struct {
		name string
		// decode is the decode unit's instance: a state, "" for no row at
		// all, or failed that many times ("failed x3").
		decode string
		// decodeFailures are how many attempts of the decode unit failed.
		decodeFailures int
		// decode2 and decode2Failures are the same for a second decode unit,
		// on node-pd-2, when the placement states one.
		decode2         string
		decode2Failures int
		// waking leaves the decode instance at a sleep level with no order
		// to sleep: a wake that has not finished.
		waking    bool
		prefill   string
		prefills  int
		offline   []string
		drain     []string
		placement string
		want      string
	}{
		{name: "decode gave up, prefill serving", decodeFailures: gaveUp, prefill: proto.InstRunning, want: unavailable},
		{name: "decode gave up, one prefill serving and one offline", decodeFailures: gaveUp, prefill: proto.InstRunning, prefills: 2, offline: []string{"node-pd-2"},
			placement: placement(`{"node_uuid":"node-pd"},{"node_uuid":"node-pd-2"}`, oneDecode), want: unavailable},
		{name: "two decode units, both gave up", decodeFailures: gaveUp, decode2Failures: gaveUp, prefill: proto.InstRunning, placement: placement(onePrefill, twoDecode), want: unavailable},
		{name: "two decode units, one gave up and one starting", decodeFailures: gaveUp, decode2: proto.InstStarting, prefill: proto.InstRunning, placement: placement(onePrefill, twoDecode), want: notReady},
		{name: "two decode units, one gave up and one not created yet", decodeFailures: gaveUp, prefill: proto.InstRunning, placement: placement(onePrefill, twoDecode), want: notReady},
		{name: "rolling restart: the old decode draining, the new one not created", decode: proto.InstDraining, prefill: proto.InstRunning, want: notReady},
		{name: "decode waking, prefill serving", decode: proto.InstRunning, waking: true, prefill: proto.InstRunning, want: `"code":"MODEL_ASLEEP"`},
		{name: "no decode row yet, prefill serving", prefill: proto.InstRunning, want: notReady},
		{name: "decode between two attempts, prefill serving", decodeFailures: 1, prefill: proto.InstRunning, want: notReady},
		{name: "decode one attempt short of giving up", decodeFailures: gaveUp - 1, prefill: proto.InstRunning, want: notReady},
		{name: "decode starting after failures, prefill serving", decode: proto.InstStarting, decodeFailures: gaveUp - 1, prefill: proto.InstRunning, want: notReady},
		{name: "decode starting, prefill serving", decode: proto.InstStarting, prefill: proto.InstRunning, want: notReady},
		{name: "decode pulling, prefill serving", decode: proto.InstPulling, prefill: proto.InstRunning, want: notReady},
		{name: "decode stopped, prefill serving", decode: proto.InstStopped, prefill: proto.InstRunning, want: notReady},
		{name: "decode gave up, the only prefill on an offline node", decodeFailures: gaveUp, prefill: proto.InstRunning, offline: []string{"node-pd"}, want: offline},
		{name: "decode gave up, prefill leaving the placement", decodeFailures: gaveUp, prefill: proto.InstRunning, placement: placement("", oneDecode), want: notReady},
		{name: "decode gave up, prefill in the gateway's drain", decodeFailures: gaveUp, prefill: proto.InstRunning, drain: []string{"prefill-0"}, want: notReady},
		{name: "both starting", decode: proto.InstStarting, prefill: proto.InstStarting, want: notReady},
		{name: "decode gave up, prefill starting", decodeFailures: gaveUp, prefill: proto.InstStarting, want: notReady},
		{name: "both failed", decodeFailures: gaveUp, prefill: proto.InstFailed, want: startFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPDHarness(t, max(tc.prefills, 1), "")
			fail := func(uuid string) {
				t.Helper()
				if err := h.st.SetInstanceFailed(uuid, proto.RuntimeFailure{Code: proto.ErrorContainerExited}, "container exited (code 127)"); err != nil {
					t.Fatal(err)
				}
			}
			if tc.placement != "" {
				if err := h.st.DB().Model(&store.Deployment{}).Where("id = ?", h.dep.ID).Update("placement", tc.placement).Error; err != nil {
					t.Fatal(err)
				}
			}
			other, err := h.st.RegisterNode("node-pd-2", store.HashToken("node-2"), "node-pd-2")
			if err != nil {
				t.Fatal(err)
			}
			// The decode units' keys, as the controller records them on the
			// rows it launches (planning.UnitRecord): a failed attempt is
			// counted against its unit by that key.
			dep, err := h.st.GetDeployment(h.dep.ID)
			if err != nil {
				t.Fatal(err)
			}
			route, err := pdRouteFor(testPlaneDeployment(dep))
			if err != nil {
				t.Fatal(err)
			}
			var keys []string
			for _, unit := range route.placement.UnitsOf(route.mode) {
				if unit.Role == "decode" {
					keys = append(keys, unit.Key())
				}
			}
			row := func(uuid string, unit int, state string) {
				t.Helper()
				nodeID := h.dep.NodeID
				if unit == 1 {
					nodeID = other.ID
				}
				expl := fmt.Sprintf(`{"pd":{"role":"decode"},"unit":{"key":%q}}`, keys[unit])
				if uuid == "decode-0" {
					if err := updateInstanceRow(h.st, uuid, map[string]any{"schedule_expl": expl}); err != nil {
						t.Fatal(err)
					}
				} else if _, err := h.st.CreateInstance(&store.Instance{UUID: uuid, DeploymentID: h.dep.ID, NodeID: nodeID, State: proto.InstStarting, APIPort: 31000 + unit, Ports: fmt.Sprintf("[%d]", 31000+unit), Role: "decode", ScheduleExpl: expl}); err != nil {
					t.Fatal(err)
				}
				switch state {
				case proto.InstFailed:
					fail(uuid)
				default:
					if err := h.st.SetInstanceState(uuid, state, ""); err != nil {
						t.Fatal(err)
					}
				}
			}
			// Unit 0 starts as the harness's running decode-0; the other
			// rows are created. A unit's live instance comes after its
			// failed attempts, as a retry does.
			unit := func(index int, state string, failures int) {
				t.Helper()
				first := fmt.Sprintf("decode-%d", index)
				if index == 0 && state == "" && failures == 0 {
					if err := h.st.DeleteInstance(first); err != nil {
						t.Fatal(err)
					}
					return
				}
				for i := range failures {
					uuid := first
					if i > 0 || index > 0 {
						uuid = fmt.Sprintf("decode-%d-failed-%d", index, i)
					}
					row(uuid, index, proto.InstFailed)
				}
				if state == "" {
					return
				}
				if failures > 0 || index > 0 {
					first = fmt.Sprintf("decode-%d-live", index)
				}
				row(first, index, state)
			}
			unit(0, tc.decode, tc.decodeFailures)
			if len(keys) > 1 {
				unit(1, tc.decode2, tc.decode2Failures)
			}
			if tc.waking {
				if err := updateInstanceRow(h.st, "decode-0", map[string]any{"sleep_level": 1}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.prefill == proto.InstFailed {
				fail("prefill-0")
			} else if err := h.st.SetInstanceState("prefill-0", tc.prefill, ""); err != nil {
				t.Fatal(err)
			}
			if tc.prefills > 1 {
				// The second prefill instance runs on the other node.
				if err := h.st.DB().Model(&store.Instance{}).Where("uuid = ?", "prefill-1").Update("node_id", other.ID).Error; err != nil {
					t.Fatal(err)
				}
			}
			h.hub.setOffline(tc.offline...)
			if len(tc.drain) > 0 {
				h.proxy.SetDraining(h.dep.ID, tc.drain, true)
			}
			h.proxy.routes.rebuild()
			rec := h.do(t, "/v1/chat/completions", pdChat)
			body := strings.TrimSpace(rec.Body.String())
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("response = %d %s, want 503", rec.Code, body)
			}
			// A whole body is compared as the wire carries it; a fragment
			// names the code of a case that pins nothing else.
			if strings.HasPrefix(tc.want, "{") && body != tc.want || !strings.Contains(body, tc.want) {
				t.Fatalf("503 body = %s\nwant %s", body, tc.want)
			}
			if len(h.decode.bodies) != 0 || len(h.prefills[0].bodies) != 0 {
				t.Fatal("a refused request reached an engine")
			}
			models := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			req.Header.Set("Authorization", "Bearer "+h.key)
			h.proxy.ModelsHandler()(models, req)
			var list struct {
				Data []struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			if err := json.Unmarshal(models.Body.Bytes(), &list); err != nil || len(list.Data) != 1 || list.Data[0].ID != "pd" {
				t.Fatalf("/v1/models = %s (%v), want the served name listed", models.Body.String(), err)
			}
		})
	}
}
