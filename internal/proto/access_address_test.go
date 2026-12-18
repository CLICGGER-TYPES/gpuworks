package proto

import (
	"encoding/json"
	"testing"
)

func TestAccessAddressWireJSONRoundTrip(t *testing.T) {
	desired := AccessAddress{
		State:           AccessAddressStateSet,
		URL:             "https://gpu.example.com:8443",
		Pins:            []string{"0123456789abcdef"},
		Retry:           true,
		ReportedReverts: 2,
	}
	raw, err := json.Marshal(desired)
	if err != nil {
		t.Fatalf("marshal desired: %v", err)
	}
	const wantDesired = `{"state":"set","url":"https://gpu.example.com:8443","pins":["0123456789abcdef"],"retry":true,"reported_reverts":2}`
	if string(raw) != wantDesired {
		t.Fatalf("desired wire JSON = %s, want %s", raw, wantDesired)
	}
	var gotDesired AccessAddress
	if err := json.Unmarshal(raw, &gotDesired); err != nil {
		t.Fatalf("unmarshal desired: %v", err)
	}
	if gotDesired.State != desired.State || gotDesired.URL != desired.URL || gotDesired.ReportedReverts != 2 || !gotDesired.Retry || len(gotDesired.Pins) != 1 {
		t.Fatalf("round-trip desired mismatch: %+v", gotDesired)
	}

	status := AccessAddressStatus{
		URL:        "https://gpu.example.com:8443",
		State:      AccessAddressNodeReverted,
		Code:       ErrorAgentAccessAddressReverted,
		Reason:     AccessAddressReasonTimeout,
		Reverts:    1,
		ProbeOK:    true,
		SwitchedAt: 1700000000,
		Previous:   "https://old.example.com:8443",
	}
	rawStatus, err := json.Marshal(status)
	if err != nil {
		t.Fatalf("marshal status: %v", err)
	}
	const wantStatus = `{"url":"https://gpu.example.com:8443","state":"reverted","code":"AGENT_ACCESS_ADDRESS_REVERTED","reason":"timeout","reverts":1,"probe_ok":true,"switched_at":1700000000,"previous":"https://old.example.com:8443"}`
	if string(rawStatus) != wantStatus {
		t.Fatalf("status wire JSON = %s, want %s", rawStatus, wantStatus)
	}

	req := AccessAddressVerifyRequest{
		URL:   "https://gpu.example.com:8443",
		Nonce: "abc123",
		Proof: json.RawMessage(`{"nonce":"abc123"}`),
	}
	rawReq, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal verify req: %v", err)
	}
	const wantReq = `{"url":"https://gpu.example.com:8443","nonce":"abc123","proof":{"nonce":"abc123"}}`
	if string(rawReq) != wantReq {
		t.Fatalf("verify req wire JSON = %s, want %s", rawReq, wantReq)
	}

	res := AccessAddressVerifyResult{OK: false, Reason: AccessAddressReasonBusy}
	rawRes, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal verify result: %v", err)
	}
	if string(rawRes) != `{"ok":false,"reason":"busy"}` {
		t.Fatalf("verify result wire JSON = %s", rawRes)
	}
}
