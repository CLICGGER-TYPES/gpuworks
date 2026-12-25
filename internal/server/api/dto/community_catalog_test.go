package dto

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// A read never carries mutation credentials. Keep explicit nulls distinct
// from omitted keys, including on an empty or not-yet-verified index.
func TestCommunityCatalogWire(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
		want  string
	}{
		{"query", CommunityCatalogQuery{Hub: "flitai", Q: "Qwen", Engine: "vllm", GPU: "H20", Source: "community", CompatibleOnly: true, Limit: 1, IndexRevision: 17, Cursor: "opaque"},
			`{"hub":"flitai","q":"Qwen","source":"community","engine":"vllm","gpu":"H20","compatible_only":true,"limit":1,"cursor":"opaque","index_revision":17}`},
		{"empty", CommunityCatalogPage{Items: []CommunityCatalogItem{}},
			`{"items":[],"total":0,"next_cursor":null,"index_revision":0,"last_verified_at":null,"expired":false}`},
		{"failed refresh", CommunityCatalogPage{Items: []CommunityCatalogItem{}, IndexRevision: 17, SyncFailed: true},
			`{"items":[],"total":0,"next_cursor":null,"index_revision":17,"last_verified_at":null,"expired":false,"sync_failed":true}`},
		{"access is local", CommunityCatalogAccess{Nodes: true, Images: true, Models: true, Deploy: true}, `{}`},
		{"unknown", CommunityFit{State: "unknown", Code: "REQUIREMENT_UNKNOWN"},
			`{"state":"unknown","code":"REQUIREMENT_UNKNOWN"}`},
		{"display", CommunityDisplay{PlanID: "P2", ReleaseID: "R20", PublisherID: "author"},
			`{"plan_id":"P2","release_id":"R20","publisher_id":"author","publisher_name":"","guide_zh":"","guide_en":"","license":"","evidence_summary":"","gpu_count":null,"min_vram_gb":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire, err := json.Marshal(tc.value)
			if err != nil {
				t.Fatal(err)
			}
			var got, want any
			if json.Unmarshal(wire, &got) != nil || json.Unmarshal([]byte(tc.want), &want) != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("got %s, want %s", wire, tc.want)
			}
		})
	}
}

func TestCommunityCatalogPaginationWire(t *testing.T) {
	const raw = `{"items":[],"engines":["sglang","vllm"],"total":0,"page":1,"next_cursor":null,"index_revision":17,"last_verified_at":null,"expired":false}`
	var empty CommunityCatalogPage
	roundTripMarketJSON(t, raw, &empty)
	if empty.Page != 1 || empty.PreviousCursor != nil || empty.LastCursor != nil || !reflect.DeepEqual(empty.Engines, []string{"sglang", "vllm"}) {
		t.Fatalf("empty filtered page: %+v", empty)
	}

	const cursors = `{"items":[],"total":45,"page":3,"previous_cursor":"prev","next_cursor":"next","last_cursor":"last","index_revision":17,"last_verified_at":null,"expired":false}`
	var page CommunityCatalogPage
	roundTripMarketJSON(t, cursors, &page)
	if page.Page != 3 || page.PreviousCursor == nil || *page.PreviousCursor != "prev" ||
		page.NextCursor == nil || *page.NextCursor != "next" || page.LastCursor == nil || *page.LastCursor != "last" {
		t.Fatalf("catalog cursors: %+v", page)
	}
}

func TestCommunityReadOnlyDetailWire(t *testing.T) {
	wire, err := json.Marshal(CommunityPlanDetail{})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(wire, &fields); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"display", "local", "last_verified_at"} {
		if string(fields[name]) != "null" {
			t.Errorf("expected explicit null for %s", name)
		}
	}
	for _, name := range []string{"plan_id", "release_id", "publisher_id", "source", "config_sha", "manifest_sha", "file_sha", "gpu_match", "checks", "diff", "files", "risks"} {
		if _, ok := fields[name]; !ok {
			t.Errorf("missing %s", name)
		}
	}
	for _, name := range []string{"preview_token", "download_grant", "can_import", "can_deploy", "etag", "accepted_risk_ids"} {
		if _, ok := fields[name]; ok {
			t.Errorf("unexpected authority %s on read", name)
		}
	}
}

func TestCommunityMarketLinkWire(t *testing.T) {
	const request = `{"link":"https://market.example/import/P2/R20"}`
	const locator = `{"hub":"flitai","plan_id":"P2","release_id":"R20"}`
	var link CommunityResolveLinkRequest
	var release CommunityRelease
	roundTripMarketJSON(t, request, &link)
	roundTripMarketJSON(t, locator, &release)
	if link.Link != "https://market.example/import/P2/R20" ||
		release != (CommunityRelease{Hub: "flitai", PlanID: "P2", ReleaseID: "R20"}) {
		t.Fatal("market link and version locator must remain distinct")
	}
	for _, tc := range []struct {
		raw    string
		target any
	}{
		{request, &CommunityRelease{}},
		{locator, &CommunityResolveLinkRequest{}},
		{`{"link":"https://market.example/import/P2/R20","hub":"other"}`, &CommunityResolveLinkRequest{}},
		{`{"hub":"flitai","plan_id":"P2","release_id":"R20","resolution_source":"release"}`, &CommunityRelease{}},
	} {
		d := json.NewDecoder(strings.NewReader(tc.raw))
		d.DisallowUnknownFields()
		if err := d.Decode(tc.target); err == nil {
			t.Errorf("unexpected fields accepted in %s", tc.raw)
		}
	}
}

func TestCommunityDetailResolutionWire(t *testing.T) {
	const unknown = `{"state":"unknown","code":"REQUIREMENT_UNKNOWN"}`
	const common = `"hub":"flitai","plan_id":"P2","release_id":"R20","publisher_id":"author","source":"community",
		"model_key":"qwen/8b","spec_name":"h20","version":"v1.0","manifest_sha":"manifest","file_sha":"file",
		"config_sha":"config","format":"yaml","size":12,"risk_count":0,"high_risk_count":0,"local":null,
		"install_state":"not_imported","gpu_match":` + unknown + `,"last_verified_at":"2026-12-18T01:00:00Z",
		"display":null,"image":"runner:v1","weights":"local","args":[],"pre_start_script":"","min_client_capabilities":[],
		"files":[{"path":"model.yaml","size":12,"sha256":"abc"}],"risks":[],"diff":[],
		"checks":{"card_count":` + unknown + `,"vram":` + unknown + `,"image":` + unknown + `,"weights":` + unknown +
		`,"placement":` + unknown + `,"deployment_permission":` + unknown + `}`
	const indexed = `"index_revision":17,"title_zh":"标题","title_en":"Title","engine":"vllm","quantization":"bf16",
		"gpus":{"vendor":"nvidia"},"recommended":false,`
	var catalog, original CommunityPlanDetail
	var direct CommunityReleaseDetail
	roundTripMarketJSON(t, `{`+indexed+common+`}`, &original)
	roundTripMarketJSON(t, `{"resolution_source":"catalog",`+indexed+common+`}`, &catalog)
	roundTripMarketJSON(t, `{"resolution_source":"release",`+common+`}`, &direct)
	if original.ResolutionSource != "" || original.IndexRevision != 17 ||
		catalog.ResolutionSource != CommunityResolutionCatalog || direct.ResolutionSource != CommunityResolutionRelease ||
		direct.LastVerifiedAt.IsZero() || direct.GPUMatch.State != "unknown" ||
		!reflect.DeepEqual(direct.CommunityReleaseSummary, catalog.CommunityReleaseSummary) ||
		!reflect.DeepEqual(direct.CommunityDetailFields, catalog.CommunityDetailFields) {
		t.Fatal("version identity, evidence or detail source changed")
	}
}

func roundTripMarketJSON(t *testing.T, raw string, target any) {
	t.Helper()
	if err := json.Unmarshal([]byte(raw), target); err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(target)
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	if json.Unmarshal(wire, &got) != nil || json.Unmarshal([]byte(raw), &want) != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %s, want %s", wire, raw)
	}
}
