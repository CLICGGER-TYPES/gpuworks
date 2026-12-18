package api

import (
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
)

// A plugin administration write whose leadership term ended under its
// pushed-state commit (PLUGIN_STATE_TERM_ENDED) is not answered as a
// refusal: the write went to the state writer's batch, which the request's
// ledger does not see, and an uninstall stopped and removed the package
// before it. Every route that can be answered it gives the unknown
// outcome, 500 CLUSTER_WRITE_OUTCOME_UNKNOWN with refused_code, no
// Retry-After and no refusal header, without exception (ADR 0147
// decision 2).
//
// go test ./internal/server/api -run TestAPluginStateWriteWhoseTermEndedIsAnUnknownOutcome
func TestAPluginStateWriteWhoseTermEndedIsAnUnknownOutcome(t *testing.T) {
	const want = `{"code":"CLUSTER_WRITE_OUTCOME_UNKNOWN","error":"the request may have taken effect before the cluster refused it (PLUGIN_STATE_TERM_ENDED); read the result back before doing it again","params":{"refused_code":"PLUGIN_STATE_TERM_ENDED"}}` + "\n"
	for _, tc := range []struct{ name, method, path, body string }{
		{"override", http.MethodPost, "/api/v1/plugins/overrides", holdOverrideBody},
		{"override withdrawn", http.MethodDelete, "/api/v1/plugins/overrides/9", ""},
		{"uninstall", http.MethodDelete, "/api/v1/plugins/acme_backup?confirm=sha256:aa", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newPluginRig(t, &fakePlugins{err: termEnded("node_holds")})
			rec := rig.do(rig.session, tc.method, tc.path, tc.body)
			if rec.Code != http.StatusInternalServerError || rec.Body.String() != want {
				t.Fatalf("%d %s, want 500 %s", rec.Code, rec.Body, want)
			}
			if ra, refusal := rec.Header().Get("Retry-After"), rec.Header().Get(proto.RefusalHeader); ra != "" || refusal != "" {
				t.Fatalf("an unknown outcome carries Retry-After %q and refusal %q", ra, refusal)
			}
		})
	}
}
