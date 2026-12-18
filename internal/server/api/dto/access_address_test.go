package dto

import (
	"encoding/json"
	"testing"
	"time"
)

func TestAccessAddressDTOWireJSON(t *testing.T) {
	ts := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	status := AccessAddressStatus{
		URL: "https://gpu.example.com",
		Check: &AccessAddressCheck{
			OK:        true,
			URL:       "https://gpu.example.com",
			CheckedAt: ts,
			Holder:    "member-1",
			Items: []AccessAddressCheckItem{
				{ID: "format", Status: "pass"},
				{ID: "tls_keys", Status: "warn", Code: "ACCESS_ADDRESS_SEVERAL_KEYS", Params: &AccessAddressCheckParams{Count: 2}, Message: "two keys"},
			},
		},
		Holder:            "member-1",
		PinCount:          2,
		PinsLastChangedAt: &ts,
		Convergence: AccessAddressConvergence{
			Known: 3,
			Total: 5,
			Buckets: []AccessAddressConvergenceBucket{
				{
					State: "converged",
					Count: 3,
					Samples: []AccessAddressNodeSample{
						{NodeUUID: "n1", NodeName: "gpu-01"},
					},
				},
			},
		},
		Entries: []AccessAddressEntry{
			{
				Kind:       "kubernetes",
				UUID:       "k1",
				Name:       "prod-k8s",
				ServerURL:  "https://gpu.example.com",
				Managed:    false,
				NeedsApply: true,
				Status:     "reapply_needed",
				Command:    "kubectl apply -f ...",
			},
		},
	}
	raw, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"url":"https://gpu.example.com","check":{"ok":true,"url":"https://gpu.example.com","checked_at":"2026-12-10T12:00:00Z","holder":"member-1","items":[{"id":"format","status":"pass"},{"id":"tls_keys","status":"warn","code":"ACCESS_ADDRESS_SEVERAL_KEYS","params":{"count":2},"message":"two keys"}]},"holder":"member-1","pin_count":2,"pins_last_changed_at":"2026-12-10T12:00:00Z","convergence":{"known":3,"total":5,"buckets":[{"state":"converged","count":3,"samples":[{"node_uuid":"n1","node_name":"gpu-01"}]}]},"entries":[{"kind":"kubernetes","uuid":"k1","name":"prod-k8s","server_url":"https://gpu.example.com","managed":false,"needs_apply":true,"status":"reapply_needed","command":"kubectl apply -f ..."}]}`
	if string(raw) != want {
		t.Fatalf("status wire JSON mismatch:\ngot:  %s\nwant: %s", raw, want)
	}

	var decoded AccessAddressStatus
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	again, err := json.Marshal(decoded)
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != want {
		t.Fatalf("round-trip mismatch:\ngot:  %s\nwant: %s", again, want)
	}

	da := DefaultAddresses{Agent: "https://gpu.example.com", Console: "https://gpu.example.com", Gateway: ""}
	daRaw, err := json.Marshal(da)
	if err != nil {
		t.Fatal(err)
	}
	wantDA := `{"agent":"https://gpu.example.com","console":"https://gpu.example.com","gateway":""}`
	if string(daRaw) != wantDA {
		t.Fatalf("default_addresses wire JSON = %s, want %s", daRaw, wantDA)
	}
}
