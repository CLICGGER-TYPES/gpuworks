package api

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The membership being unavailable is a refusal only while nothing was
// sent: the read before any change (GET, and the read a removal or a
// replacement starts with) answers 503 with retry, and so does an error
// without a code there. Once the membership change was sent (marked on the
// request's write ledger first), any failure may follow a change that took
// effect: the unknown outcome, 500 with the refused code, no Retry-After. A
// pending revocation only follows a member that left the membership, so it
// is always the unknown outcome, written by the same rewrite (ADR 0147
// decisions 2 and 3 B).
//
// go test ./internal/server/api -run TestClusterMembershipUnavailableIsARefusalOnlyBeforeTheChange
func TestClusterMembershipUnavailableIsARefusalOnlyBeforeTheChange(t *testing.T) {
	unavailable := messages.WrapProductError(messages.ErrorClusterMembershipUnavailable, "unavailable", nil, errors.New("members: connection refused"))
	pending := messages.WrapProductError(messages.ErrorClusterMemberRevocationPending, "pending", map[string]any{"key_fingerprint": memberKey("a")}, errors.New("revocation write failed"))
	refused := func(text string) string {
		return `{"code":"CLUSTER_MEMBERSHIP_UNAVAILABLE","error":"` + text + `","retry":true}` + "\n"
	}
	unknown := `{"code":"CLUSTER_WRITE_OUTCOME_UNKNOWN","error":"the request may have taken effect before the cluster refused it (CLUSTER_MEMBERSHIP_UNAVAILABLE); read the result back before doing it again","params":{"refused_code":"CLUSTER_MEMBERSHIP_UNAVAILABLE"}}` + "\n"
	revocationPending := `{"code":"CLUSTER_WRITE_OUTCOME_UNKNOWN","error":"the request may have taken effect before the cluster refused it (CLUSTER_MEMBER_REVOCATION_PENDING); read the result back before doing it again","params":{"refused_code":"CLUSTER_MEMBER_REVOCATION_PENDING"}}` + "\n"
	generic := "the cluster membership could not be read or changed now; send the same request again"

	routes := []struct{ route, method, path, body string }{
		{"GET /api/v1/cluster/members", http.MethodGet, "/api/v1/cluster/members", ""},
		{"POST /api/v1/cluster/members/remove", http.MethodPost, "/api/v1/cluster/members/remove", `{"key_fingerprint":"` + memberKey("a") + `"}`},
		{"POST /api/v1/cluster/members/replace", http.MethodPost, "/api/v1/cluster/members/replace", `{"key_fingerprint":"` + memberKey("a") + `","replacement_key_fingerprint":"` + memberKey("b") + `"}`},
	}
	for _, tc := range []struct {
		name    string
		err     error
		changed bool
		write   bool // only a removal or a replacement sends a change
		status  int
		body    string
	}{
		{name: "read failed before any change", err: unavailable, status: http.StatusServiceUnavailable, body: refused("unavailable")},
		{name: "a deadline before any change", err: context.DeadlineExceeded, status: http.StatusServiceUnavailable, body: refused(generic)},
		{name: "an uncoded failure before any change", err: messages.NewProductError("SOME_OTHER_CODE", "other", nil), status: http.StatusServiceUnavailable, body: refused(generic)},
		{name: "the change failed", err: unavailable, changed: true, write: true, status: http.StatusInternalServerError, body: unknown},
		{name: "the read after the change failed", err: errors.Join(errors.New("leadership lost"), unavailable), changed: true, write: true, status: http.StatusInternalServerError, body: unknown},
		{name: "a deadline after the change", err: context.DeadlineExceeded, changed: true, write: true, status: http.StatusInternalServerError, body: unknown},
		{name: "revocation pending", err: pending, changed: true, write: true, status: http.StatusInternalServerError, body: revocationPending},
		// Not sent by the Service without a change, and no 503 even so.
		{name: "revocation pending without a mark", err: pending, write: true, status: http.StatusInternalServerError, body: revocationPending},
	} {
		for _, r := range routes {
			if tc.write && r.method == http.MethodGet {
				continue
			}
			t.Run(tc.name+" on "+r.route, func(t *testing.T) {
				rig := newMembershipRig(t, &fakeMembership{err: tc.err, changed: tc.changed})
				watch := watchLedgers(t)
				rec := rig.do(t, r.method, r.path, rig.session, r.body)
				if rec.Code != tc.status || rec.Body.String() != tc.body {
					t.Fatalf("%d %s, want %d %s", rec.Code, rec.Body, tc.status, tc.body)
				}
				retryAfter, refusal := rec.Header().Get("Retry-After"), rec.Header().Get(proto.RefusalHeader)
				if tc.status == http.StatusServiceUnavailable {
					if retryAfter != "2" {
						t.Fatalf("a refusal says when to ask again: Retry-After %q", retryAfter)
					}
					expectRefusalBeforeWork(t, watch, r.route, messages.ErrorClusterMembershipUnavailable)
					return
				}
				if retryAfter != "" || refusal != "" {
					t.Fatalf("an unknown outcome carries Retry-After %q and refusal %q", retryAfter, refusal)
				}
			})
		}
	}
}
