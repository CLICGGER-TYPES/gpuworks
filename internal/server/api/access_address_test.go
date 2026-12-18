package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type fakeAccessAddressServer struct {
	StaticServerSettings
	listen       dto.ServerListen
	status       dto.AccessAddressStatus
	check        dto.AccessAddressCheck
	saveResp     dto.AccessAddressSaveResponse
	savePass     bool
	cleared      bool
	retryResp    dto.AccessAddressRetryResponse
	lastActor    string
	proofHandled bool
	nodeStates   map[string]string
}

func (f *fakeAccessAddressServer) NodeAccessAddressStates() map[string]string {
	return f.nodeStates
}

func (f *fakeAccessAddressServer) Listen() dto.ServerListen { return f.listen }

func (f *fakeAccessAddressServer) AccessAddressStatus(context.Context) (dto.AccessAddressStatus, error) {
	return f.status, nil
}

func (f *fakeAccessAddressServer) CheckAccessAddress(_ context.Context, rawURL string) dto.AccessAddressCheck {
	out := f.check
	if out.URL == "" {
		out.URL = rawURL
	}
	return out
}

func (f *fakeAccessAddressServer) SaveAccessAddress(_ context.Context, rawURL, actor string) (dto.AccessAddressSaveResponse, bool, error) {
	f.lastActor = actor
	out := f.saveResp
	if out.URL == "" {
		out.URL = rawURL
	}
	return out, f.savePass, nil
}

func (f *fakeAccessAddressServer) ClearAccessAddress(_ context.Context, actor string) error {
	f.lastActor = actor
	f.cleared = true
	return nil
}

func (f *fakeAccessAddressServer) RetryAccessAddressReverted(_ context.Context, _ dto.AccessAddressRetryRequest, actor string) (dto.AccessAddressRetryResponse, error) {
	f.lastActor = actor
	return f.retryResp, nil
}

func (f *fakeAccessAddressServer) ServeEntryProof(w http.ResponseWriter, r *http.Request) {
	f.proofHandled = true
	w.Header().Set("Cache-Control", "no-store")
	if !validEntryProofNonce(r.URL.Query().Get("nonce")) {
		writeProductError(w, http.StatusBadRequest, messages.ErrorEntryProofNonceInvalid, "invalid nonce", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"kind": "single", "proof": "ok"})
}

func TestAccessAddressRoutesContract(t *testing.T) {
	ts := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	fake := &fakeAccessAddressServer{
		status: dto.AccessAddressStatus{
			URL:      "https://gpu.example.com",
			PinCount: 1,
			Convergence: dto.AccessAddressConvergence{
				Known:   2,
				Total:   2,
				Buckets: []dto.AccessAddressConvergenceBucket{{State: "converged", Count: 2, Samples: []dto.AccessAddressNodeSample{}}},
			},
			Entries: []dto.AccessAddressEntry{},
		},
		check: dto.AccessAddressCheck{
			OK:        true,
			CheckedAt: ts,
			Items:     []dto.AccessAddressCheckItem{{ID: "format", Status: "pass"}},
		},
		saveResp: dto.AccessAddressSaveResponse{
			URL:                 "http://gpu.example.com",
			Check:               dto.AccessAddressCheck{OK: true, URL: "http://gpu.example.com", CheckedAt: ts, Items: []dto.AccessAddressCheckItem{{ID: "format", Status: "pass"}}},
			HTTPSNodesStaying:   3,
			HTTPSEntriesStaying: 1,
		},
		savePass: true,
		retryResp: dto.AccessAddressRetryResponse{
			Items:     []dto.AccessAddressRetryItem{{NodeUUID: "n1", OK: true}},
			Total:     1,
			Succeeded: 1,
		},
	}
	rig := newTokenRig(t, func(d *Deps) { d.Server = fake })
	member := sessionFor(t, rig, "user")

	// Auth matrix: anonymous 401, non-admin member 403.
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/access-address", ""},
		{http.MethodPost, "/api/v1/access-address/check", `{"url":"https://gpu.example.com"}`},
		{http.MethodPut, "/api/v1/access-address", `{"url":"https://gpu.example.com"}`},
		{http.MethodDelete, "/api/v1/access-address", ""},
		{http.MethodPost, "/api/v1/access-address/retry", `{"filter":"reverted"}`},
	} {
		if rec := rig.do("", tc.method, tc.path, tc.body); rec.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous %s %s = %d, want 401", tc.method, tc.path, rec.Code)
		}
		if rec := rig.do(member, tc.method, tc.path, tc.body); rec.Code != http.StatusForbidden {
			t.Fatalf("member %s %s = %d, want 403", tc.method, tc.path, rec.Code)
		}
	}

	// Unsupported method 405 and unknown subpath 404.
	if rec := rig.do(rig.session, http.MethodPatch, "/api/v1/access-address", `{}`); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PATCH = %d, want 405", rec.Code)
	}
	if rec := rig.do(rig.session, http.MethodGet, "/api/v1/access-address/extra", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("GET extra = %d, want 404", rec.Code)
	}

	// Entry proof is anonymous and validates nonce.
	if rec := rig.do("", http.MethodGet, "/api/v1/entry-proof?nonce=short", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad nonce = %d, want 400", rec.Code)
	}
	if rec := rig.do("", http.MethodGet, "/api/v1/entry-proof?nonce=0123456789abcdef", ""); rec.Code != http.StatusOK || !fake.proofHandled {
		t.Fatalf("valid entry-proof = %d handled=%t", rec.Code, fake.proofHandled)
	}

	// GET status.
	rec := rig.do(rig.session, http.MethodGet, "/api/v1/access-address", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"url":"https://gpu.example.com"`) {
		t.Fatalf("GET status = %d %s", rec.Code, rec.Body)
	}

	// POST check validation and success.
	if rec := rig.do(rig.session, http.MethodPost, "/api/v1/access-address/check", `{"url":""}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty check = %d, want 400", rec.Code)
	}
	if rec := rig.do(rig.session, http.MethodPost, "/api/v1/access-address/check", `{"url":"https://gpu.example.com"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST check = %d %s", rec.Code, rec.Body)
	}

	// PUT save success (with http non-migrating counts).
	rec = rig.do(rig.session, http.MethodPut, "/api/v1/access-address", `{"url":"http://gpu.example.com"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"https_nodes_staying":3`) || !strings.Contains(rec.Body.String(), `"https_entries_staying":1`) {
		t.Fatalf("PUT save = %d %s", rec.Code, rec.Body)
	}

	// PUT save failure returns 409 with itemized check results.
	fake.savePass = false
	fake.saveResp = dto.AccessAddressSaveResponse{
		Check: dto.AccessAddressCheck{
			OK:    false,
			URL:   "https://bad.example.com",
			Items: []dto.AccessAddressCheckItem{{ID: "lookup", Status: "fail", Code: messages.ErrorAccessAddressLookupFailed, Params: &dto.AccessAddressCheckParams{Host: "bad.example.com"}, Message: "lookup failed"}},
		},
	}
	rec = rig.do(rig.session, http.MethodPut, "/api/v1/access-address", `{"url":"https://bad.example.com"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), messages.ErrorAccessAddressLookupFailed) || !strings.Contains(rec.Body.String(), `"check":{`) {
		t.Fatalf("PUT failed check = %d %s", rec.Code, rec.Body)
	}

	// DELETE clears.
	if rec := rig.do(rig.session, http.MethodDelete, "/api/v1/access-address", ""); rec.Code != http.StatusNoContent || !fake.cleared {
		t.Fatalf("DELETE = %d cleared=%t", rec.Code, fake.cleared)
	}

	// POST retry batch.
	if rec := rig.do(rig.session, http.MethodPost, "/api/v1/access-address/retry", `{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty retry = %d, want 400", rec.Code)
	}
	if rec := rig.do(rig.session, http.MethodPost, "/api/v1/access-address/retry", `{"node_uuids":["n1"]}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"succeeded":1`) {
		t.Fatalf("POST retry = %d %s", rec.Code, rec.Body)
	}

	// Generic settings routes exclude and reject access_address.
	if err := rig.st.SetAccessAddress(t.Context(), "https://gpu.example.com", nil); err != nil {
		t.Fatal(err)
	}
	if rec := rig.do(rig.session, http.MethodGet, "/api/v1/settings", ""); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), store.SettingAccessAddress.String()) {
		t.Fatalf("GET /settings leaked access_address: %s", rec.Body)
	}
	if rec := rig.do(rig.session, http.MethodPut, "/api/v1/settings/"+store.SettingAccessAddress.String(), `{"url":"https://x"}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), ErrorSettingHasOwnRoute) {
		t.Fatalf("PUT /settings/access_address = %d %s, want 400 SETTING_HAS_OWN_ROUTE", rec.Code, rec.Body)
	}
}

func TestConsoleManifestDefaultAddressesByListenerFunction(t *testing.T) {
	cases := []struct {
		name    string
		saved   string
		listen  dto.ServerListen
		want    *dto.DefaultAddresses
	}{
		{
			name:  "unset",
			saved: "",
			want:  nil,
		},
		{
			name:  "same_listener_default",
			saved: "https://gpu.example.com",
			listen: dto.ServerListen{
				Running: []dto.ServerBinding{
					{Addr: "0.0.0.0:8800", Functions: []string{"console", "agent", "gateway"}},
				},
			},
			want: &dto.DefaultAddresses{
				Agent:   "https://gpu.example.com",
				Console: "https://gpu.example.com",
				Gateway: "https://gpu.example.com",
			},
		},
		{
			name:  "split_listeners_by_function",
			saved: "https://agent.example.com",
			listen: dto.ServerListen{
				Running: []dto.ServerBinding{
					{Addr: "10.0.0.11:8800", Functions: []string{"console"}},
					{Addr: "10.0.0.11:9443", Functions: []string{"agent"}},
					{Addr: "10.0.0.11:8080", Functions: []string{"gateway"}},
					// Loopback serves everything, but must not cause false sharing.
					{Addr: "127.0.0.1:8800", Functions: []string{"console", "agent", "gateway"}},
				},
			},
			want: &dto.DefaultAddresses{
				Agent:   "https://agent.example.com",
				Console: "",
				Gateway: "",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeAccessAddressServer{listen: tc.listen}
			rig := newTokenRig(t, func(d *Deps) { d.Server = fake })
			if tc.saved != "" {
				if err := rig.st.SetAccessAddress(t.Context(), tc.saved, nil); err != nil {
					t.Fatal(err)
				}
			}
			rec := rig.do(rig.session, http.MethodGet, "/api/v1/console/manifest", "")
			if rec.Code != http.StatusOK {
				t.Fatalf("manifest = %d %s", rec.Code, rec.Body)
			}
			var m dto.ConsoleManifest
			if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
				t.Fatal(err)
			}
			if tc.want == nil {
				if m.DefaultAddresses != nil {
					t.Fatalf("DefaultAddresses = %+v, want nil", m.DefaultAddresses)
				}
				return
			}
			if m.DefaultAddresses == nil || *m.DefaultAddresses != *tc.want {
				t.Fatalf("DefaultAddresses = %+v, want %+v", m.DefaultAddresses, tc.want)
			}
		})
	}
}

func TestListNodesAccessAddressFilterAndDTO(t *testing.T) {
	fake := &fakeAccessAddressServer{nodeStates: map[string]string{}}
	rig := newTokenRig(t, func(d *Deps) { d.Server = fake })

	nStay, _, err := rig.st.CreateNodePending("https-node")
	if err != nil {
		t.Fatal(err)
	}
	nConv, _, err := rig.st.CreateNodePending("conv-node")
	if err != nil {
		t.Fatal(err)
	}
	fake.nodeStates[nStay.UUID] = "downgrade_refused"
	fake.nodeStates[nConv.UUID] = "converged"

	rec := rig.do(rig.session, http.MethodGet, "/api/v1/nodes?page=1&page_size=20&access_address=downgrade_refused", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /nodes?access_address=downgrade_refused = %d %s", rec.Code, rec.Body)
	}
	var page dto.NodePage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].UUID != nStay.UUID || page.Items[0].AccessAddressState != "downgrade_refused" {
		t.Fatalf("filtered page items = %+v, want only %s", page.Items, nStay.UUID)
	}

	bad := rig.do(rig.session, http.MethodGet, "/api/v1/nodes?page=1&page_size=20&access_address=bogus_state", "")
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("invalid access_address filter = %d %s, want 400", bad.Code, bad.Body)
	}
}
