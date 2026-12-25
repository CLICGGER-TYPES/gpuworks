package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Exercise the real route with an empty catalog, an enabled Hub and receipts.
// No case, including a successful resolution, may reach that Hub.
func TestCommunityLinkResolution(t *testing.T) {
	r := onlineRig(t, true)
	before, err := r.db.CommunityStreams(t.Context(), "flitai")
	requireImport(t, err)
	if len(before) != 2 {
		t.Fatal("expected only the provisioned keys and revocations")
	}
	var vectors struct {
		Origin    string   `json:"market_origin"`
		Invalid   []string `json:"invalid"`
		Untrusted []string `json:"untrusted"`
		Bodies    []string `json:"invalid_json_bodies"`
	}
	requireImport(t, json.Unmarshal(importFixture(t, "market-links.json"), &vectors))
	const path = "/api/v1/community/imports/resolve-link"
	const kind = "application/json"
	const invalid = messages.ErrorCommunityLinkInvalid
	body := func(link string) string {
		data, err := json.Marshal(map[string]string{"link": link})
		requireImport(t, err)
		return string(data)
	}
	post := func(query, media, input string, status int, code, want string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path+query, strings.NewReader(input))
		req.Header.Set("Authorization", "Bearer "+r.token)
		req.Header.Set("Content-Type", media)
		w := r.send(req)
		expectImport(t, w, status, code)
		if w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "https:") {
			t.Errorf("cacheable response or reflected link")
		}
		if status == 200 && strings.TrimSpace(w.Body.String()) != want {
			t.Errorf("expected only exact release fields, got %s", w.Body)
		}
	}

	const suffix = "/import/P2/" + onlineRelease
	local := body(r.server.URL + suffix)
	shared := body(vectors.Origin + suffix)
	post("", kind, local, 200, "", onlineSelection)
	post("", kind, shared, 422, messages.ErrorCommunityUntrusted, "")
	r.connectWithOrigin(t, vectors.Origin)
	post("", kind, local, 422, messages.ErrorCommunityUntrusted, "")
	post("", kind+"; charset=utf-8", shared, 200, "", onlineSelection)
	post("", kind, body("https://MARKET.example:443/import/P2+CUDA/R20.rc-1"), 200, "", `{"hub":"flitai","plan_id":"P2+CUDA","release_id":"R20.rc-1"}`)
	for _, link := range vectors.Untrusted {
		post("", kind, body(link), 422, messages.ErrorCommunityUntrusted, "")
	}
	for _, link := range append(vectors.Invalid,
		" https://market.example/import/P2/R20", "https://market.example/import/P2/R20\n",
		"https://market.example:0"+suffix, "https://market.example:"+suffix,
		"https://market.example:65536"+suffix, "https://market..example"+suffix,
		"https://[market.example]"+suffix, "https://market.example/import/P2/R20?x=1",
		"https://market.example/import/P2/R20#section", "https://market.example/import/P2/R2 0") {
		post("", kind, body(link), 400, invalid, "")
	}
	for _, raw := range append(vectors.Bodies, "", "[]", "{}", "null", strings.Repeat(" ", 4097)+shared,
		`{"Link":"https://market.example/import/P2/R20"}`,
		`{"https://market.example/private":1,"https://market.example/private":2}`,
		`{"link":"https://market.example/import/P2/R20","hub":"flitai"}`,
		`{"link":"https://market.example/import/P2/R20","\u006cink":"https://market.example/import/P2/R21"}`) {
		post("", kind, raw, 400, invalid, "")
	}
	post("?", kind, shared, 400, invalid, "")
	post("?hub=other", kind, shared, 400, invalid, "")
	post("", "text/plain", shared, 400, invalid, "")
	if calls := r.check(t, 0, 0, 0); calls != 0 {
		t.Fatalf("resolution made %d requests", calls)
	}
	r.checkRows(t, 0, 0, 0, 0)
	r.checkHeads(t, before)
}
