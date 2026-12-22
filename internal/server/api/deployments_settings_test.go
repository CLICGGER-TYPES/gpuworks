package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// deploymentSettingRoutes are the routes that change one setting of a
// deployment, each with a body it accepts.
var deploymentSettingRoutes = []struct{ tail, body string }{
	{"routing", `{"routing_policy":"failover"}`},
	{"health-check", `{"enabled":false,"threshold_sec":30}`},
	{"tokenize", `{"enabled":false}`},
	{"node-replacement", `{"after_sec":120}`},
	{"yield-policy", `{"policy":"never"}`},
	{"placement-mode", `{"mode":"auto"}`},
}

// What the path names is looked up before the body is read: a missing
// deployment is a 404 even when the body is malformed, and a malformed body
// for one that exists is a 400.
func TestASettingOfAMissingDeploymentIsNotFoundWhateverTheBody(t *testing.T) {
	rig := newYieldPolicyRig(t)
	missing := &store.Deployment{ID: 999999}
	for _, route := range deploymentSettingRoutes {
		t.Run(route.tail, func(t *testing.T) {
			for _, body := range []string{route.body, `{"x":`, ``} {
				rec := rig.do(rig.session, http.MethodPut, schedPath(missing, route.tail), body)
				if rec.Code != http.StatusNotFound || strings.TrimSpace(rec.Body.String()) != `{"code":"NOT_FOUND","error":"not found"}` {
					t.Fatalf("missing deployment, body %q = %d %s, want 404 NOT_FOUND", body, rec.Code, rec.Body)
				}
			}
			if rec := rig.do(rig.session, http.MethodPut, schedPath(rig.multi, route.tail), `{"x":`); rec.Code != http.StatusBadRequest {
				t.Fatalf("malformed body = %d %s, want 400", rec.Code, rec.Body)
			}
			if rec := rig.do(rig.session, http.MethodPut, schedPath(rig.multi, route.tail), route.body); rec.Code != http.StatusOK {
				t.Fatalf("PUT %s = %d %s, want 200", route.body, rec.Code, rec.Body)
			}
		})
	}
}

// Every refusal of a setting is a 400 with its code, text and params, and
// leaves the deployment as it was.
func TestDeploymentSettingRefusals(t *testing.T) {
	rig := newYieldPolicyRig(t)
	threshold := func(sec int) string {
		return fmt.Sprintf(`{"code":"FIELD_INVALID","error":"health_check_threshold_sec is out of range","params":{"detail":"health_check_threshold_sec must be between 1 and 600 seconds (got %d)","field":"health_check_threshold_sec"}}`, sec)
	}
	const (
		mode        = `{"code":"FIELD_INVALID","error":"mode is auto or manual","params":{"field":"mode"}}`
		replacement = `{"code":"NODE_REPLACEMENT_INVALID","error":"after_sec is 0 (never) or 60 to 604800","params":{"maximum":604800,"minimum":60}}`
	)
	for _, tc := range []struct {
		name string
		dep  *store.Deployment
		tail string
		body string
		want string
	}{
		{"unknown routing policy, named trimmed", rig.plain, "routing", `{"routing_policy":" sideways "}`, `{"code":"ROUTING_POLICY_INVALID","error":"routing_policy is invalid","params":{"routing_policy":"sideways"}}`},
		{"threshold below", rig.plain, "health-check", `{"enabled":false,"threshold_sec":-1}`, threshold(-1)},
		{"threshold above", rig.plain, "health-check", `{"enabled":false,"threshold_sec":601}`, threshold(601)},
		{"threshold before the model", rig.plain, "health-check", `{"enabled":true,"threshold_sec":601}`, threshold(601)},
		{"health check of an unknown model", rig.plain, "health-check", `{"enabled":true}`, `{"code":"FIELD_INVALID","error":"the model has no operation supported by health checks","params":{"detail":"health checks require chat, text completion, embeddings, reranking or System One decisions","field":"health_check"}}`},
		{"tokenize not stated", rig.plain, "tokenize", `{}`, `{"code":"FIELD_INVALID","error":"enabled is required","params":{"detail":"enabled must be true or false","field":"enabled"}}`},
		{"replacement wait below", rig.plain, "node-replacement", `{"after_sec":59}`, replacement},
		{"replacement wait above", rig.plain, "node-replacement", `{"after_sec":604801}`, replacement},
		{"yield policy that cannot sleep", rig.plain, "yield-policy", `{"policy":"idle"}`, `{"code":"SLEEP_NOT_ENABLED","error":"sleep mode was not enabled for this deployment","params":{"engine":"vllm"}}`},
		{"yield policy of several nodes", rig.multi, "yield-policy", `{"policy":"idle"}`, `{"code":"YIELD_POLICY_SHAPE","error":"only a single-node deployment shares its cards by yield policy"}`},
		{"unknown placement mode", rig.multi, "placement-mode", `{"mode":"Auto"}`, mode},
		{"placement mode before shape", rig.plain, "placement-mode", `{"mode":""}`, mode},
		{"placement mode of one node", rig.plain, "placement-mode", `{"mode":"auto"}`, `{"code":"PLACEMENT_MODE_SHAPE","error":"a single-node deployment states its placement in its node requirements"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, err := rig.st.GetDeployment(tc.dep.ID)
			if err != nil {
				t.Fatal(err)
			}
			rec := rig.do(rig.session, http.MethodPut, schedPath(tc.dep, tc.tail), tc.body)
			if rec.Code != http.StatusBadRequest || strings.TrimSpace(rec.Body.String()) != tc.want {
				t.Fatalf("PUT %s %s = %d %s\nwant 400 %s", tc.tail, tc.body, rec.Code, rec.Body, tc.want)
			}
			after, err := rig.st.GetDeployment(tc.dep.ID)
			if err != nil || !after.UpdatedAt.Equal(before.UpdatedAt) {
				t.Fatalf("a refused request wrote the deployment: %+v, %v", after, err)
			}
		})
	}
}

// Both ends of the health check threshold are accepted, and 0 keeps the
// stored one; a deployment whose model is unknown can still turn it off.
func TestHealthCheckThresholdBounds(t *testing.T) {
	rig := newYieldPolicyRig(t)
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"enabled":false,"threshold_sec":1}`, 1},
		{`{"enabled":false,"threshold_sec":600}`, 600},
		{`{"enabled":false,"threshold_sec":0}`, 600},
		{`{}`, 600},
	} {
		if rec := rig.do(rig.session, http.MethodPut, schedPath(rig.plain, "health-check"), tc.body); rec.Code != http.StatusOK {
			t.Fatalf("PUT %s = %d %s", tc.body, rec.Code, rec.Body)
		}
		if row, err := rig.st.GetDeployment(rig.plain.ID); err != nil || row.HealthCheck || row.HealthCheckThresholdSec != tc.want {
			t.Fatalf("after %s stored %+v, %v; want %d s", tc.body, row, err, tc.want)
		}
	}
}
