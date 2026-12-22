//go:build linux && dqlite

package app

import (
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// closedHolderRefusal answers whether w is the 503 a closed holder gives:
// no verdict, labelled authorization-unavailable, with code in the code
// header and no byte of the file.
func closedHolderRefusal(w *httptest.ResponseRecorder, code string) bool {
	return w.Code == http.StatusServiceUnavailable &&
		w.Header().Get(materialRefusalHeader) == materialRefusalAuthorization &&
		w.Header().Get(materialManifestRefusalHeader) == code
}

// GWKS-1107. A holder whose data a restore superseded refuses every caller
// on all four routes, member or not; one whose clock is off beyond the
// limit refuses only callers that are not database members; both answer
// 503 without a verdict that names the holder's closing code; a holder with
// no closing reason serves as before (ADR 0148 decision 1, ADR 0109
// decision 19).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialHoldersRefuseForTheirOwnClosingReason ./internal/server/app
func TestMaterialHoldersRefuseForTheirOwnClosingReason(t *testing.T) {
	f := newHolderGateFixture(t)
	logo := strings.Repeat("c", 64)
	openMaterialHoldersForTest(f.receiver, materialWanted{Items: []materialsync.Item{{Class: MaterialModelLogo, Key: logo, Path: "model-logos/" + logo + ".png"}}},
		store.ClusterTransportMember{ID: 1, KeyFingerprint: f.seedKey})
	handler := f.routes()
	var reason materialHolderClosure
	f.receiver.Holders().SetClosure(func() materialHolderClosure { return reason })

	// No closing reason: the member gets the 404 of a wanted file this
	// holder lacks, the joiner within its window the same.
	for _, route := range holderRoutes[:3] {
		for name, leaf := range map[string]*x509.Certificate{"member": f.seed, "joiner": f.invited} {
			if w := ask(handler, route, leaf, logo, 10); w.Code != http.StatusNotFound {
				t.Fatalf("%s open, %s: %d %v, want 404", route.name, name, w.Code, w.Header())
			}
		}
	}

	reason = materialHolderClosure{Code: messages.ErrorClusterDataSuperseded}
	for _, route := range holderRoutes {
		for name, w := range map[string]*httptest.ResponseRecorder{
			"member":  ask(handler, route, f.seed, logo, 10),
			"joiner":  ask(handler, route, f.invited, logo, 10),
			"unknown": ask(handler, route, f.unknown, logo, 10),
		} {
			if !closedHolderRefusal(w, messages.ErrorClusterDataSuperseded) {
				t.Fatalf("%s superseded, %s: %d %v, want 503 %s", route.name, name, w.Code, w.Header(), messages.ErrorClusterDataSuperseded)
			}
		}
	}

	reason = materialHolderClosure{Code: api.ErrorClusterClockSkew, NonMembersOnly: true}
	for _, route := range holderRoutes {
		if w := ask(handler, route, f.invited, logo, 10); !closedHolderRefusal(w, api.ErrorClusterClockSkew) {
			t.Fatalf("%s clock skew, joiner: %d %v, want 503 %s", route.name, w.Code, w.Header(), api.ErrorClusterClockSkew)
		}
	}
	for _, route := range holderRoutes[:3] {
		if w := ask(handler, route, f.seed, logo, 10); w.Code != http.StatusNotFound {
			t.Fatalf("%s clock skew, member: %d %v, want the member served (404 of a file it lacks)", route.name, w.Code, w.Header())
		}
	}
}

// GWKS-1107. A reader of a holder route keeps the closing code a no-verdict
// 503 carries, and gives a 503 without a code none: never
// MATERIAL_MANIFEST_INTERRUPTED read into it (ADR 0148 decision 1).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialHolderStatusKeepsOnlyTheAnsweredCode ./internal/server/app
func TestMaterialHolderStatusKeepsOnlyTheAnsweredCode(t *testing.T) {
	answer := func(status int, label, code string) *http.Response {
		h := http.Header{}
		if label != "" {
			h.Set(materialRefusalHeader, label)
		}
		if code != "" {
			h.Set(materialManifestRefusalHeader, code)
		}
		return &http.Response{StatusCode: status, Header: h}
	}
	for _, tc := range []struct {
		name         string
		response     *http.Response
		code         string
		unauthorized bool
	}{
		{"superseded", answer(503, materialRefusalAuthorization, messages.ErrorClusterDataSuperseded), messages.ErrorClusterDataSuperseded, true},
		{"clock skew", answer(503, materialRefusalAuthorization, api.ErrorClusterClockSkew), api.ErrorClusterClockSkew, true},
		{"cluster unavailable", answer(503, materialRefusalAuthorization, api.ErrorClusterUnavailable), api.ErrorClusterUnavailable, true},
		{"not open yet", answer(503, materialRefusalAuthorization, ""), "", true},
		{"a code no holder closes with", answer(503, materialRefusalAuthorization, messages.ErrorMaterialManifestNotCurrent), "", true},
		{"forbidden", answer(403, "", messages.ErrorMaterialReadForbidden), messages.ErrorMaterialReadForbidden, false},
	} {
		status := newMaterialHolderStatus(tc.response, "read")
		if status.Code() != tc.code || status.Unauthorized() != tc.unauthorized {
			t.Fatalf("%s: code %q unauthorized %v, want %q %v", tc.name, status.Code(), status.Unauthorized(), tc.code, tc.unauthorized)
		}
		if materialHolderAnswerOf(status) != map[bool]materialHolderAnswer{true: answerNoVerdict, false: answerForbidden}[tc.unauthorized] {
			t.Fatalf("%s: answer %v", tc.name, materialHolderAnswerOf(status))
		}
	}
}
