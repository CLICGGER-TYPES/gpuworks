package dto

import (
	"encoding/json"
	"testing"
)

func TestTemplateRepositoryWire(t *testing.T) {
	const view = `{"mode":"offline","revision":"r1","hub_id":"team","endpoint":"","market_origin":"","flitai_endpoint":"","flitai_origin":"","private_only":true,"enabled":false,"trusted_hubs":["team"],"offline_hub":"team","offline_count":2,"offline_expires_at":"2027-02-01T00:00:00Z","offline_unavailable":false,"read_only":false}`
	var got TemplateRepository
	if err := json.Unmarshal([]byte(view), &got); err != nil || got.Mode != "offline" || got.Enabled || !got.PrivateOnly || got.OfflineCount != 2 || got.TrustedHubs[0] != "team" {
		t.Fatalf("invalid repository: %+v %v", got, err)
	}
	if raw, err := json.Marshal(got); err != nil || string(raw) != view {
		t.Fatalf("repository response fields: %s %v", raw, err)
	}
	const update = `{"mode":"private","revision":"r1","enabled":true,"hub_id":"team","endpoint":"https://hub.internal","trust":"public trust file"}`
	var req TemplateRepositoryUpdate
	if err := json.Unmarshal([]byte(update), &req); err != nil || req.Endpoint != "https://hub.internal" || !req.Enabled || req.MarketOrigin != "" {
		t.Fatalf("invalid change: %+v %v", req, err)
	}
	if raw, err := json.Marshal(req); err != nil || string(raw) != update {
		t.Fatalf("update: %s %v", raw, err)
	}
}
