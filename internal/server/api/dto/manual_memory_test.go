package dto

import (
	"encoding/json"
	"testing"
)

func TestEvaluateManualGPUStartupWire(t *testing.T) {
	const nodes = `[{"selectable":true,"manual_gpu_count":2,"manual_gpu_selection":true,"uuid":"a","name":"node-a","eligible":false},{"selectable":false,"uuid":"b","name":"node-b","eligible":false}]`
	const warnings = `[{"code":"PLANNING_MANUAL_GPU_STARTUP","params":{"available_gib":"21.6","node":"node-a","rank":0,"required_gib":"38.0","role":"prefill"}}]`
	var back EvaluateResponse
	if err := json.Unmarshal([]byte(`{"eligible_nodes":`+nodes+`,"warnings":`+warnings+`}`), &back); err != nil {
		t.Fatal(err)
	}
	if len(back.EligibleNodes) != 2 || !back.EligibleNodes[0].Selectable || back.EligibleNodes[0].ManualGPUCount != 2 || back.EligibleNodes[1].Selectable ||
		marshalString(t, back.EligibleNodes) != nodes || marshalString(t, back.Warnings) != warnings {
		t.Fatalf("unexpected wire: %s", marshalString(t, back))
	}
	for _, hide := range []bool{false, true} {
		var out EvaluateResponse
		raw := marshalString(t, EvaluateResponse{Breakdown: &EvaluateBreakdown{HideFitSummary: hide}})
		if err := json.Unmarshal([]byte(raw), &out); err != nil || out.Breakdown == nil || out.Breakdown.HideFitSummary != hide {
			t.Fatalf("round trip: %v %s", err, raw)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(marshalString(t, out.Breakdown)), &fields); err != nil {
			t.Fatal(err)
		}
		v, ok := fields["hide_fit_summary"]
		if ok != hide || hide && string(v) != "true" || string(fields["fits"]) != "false" {
			t.Fatalf("unexpected fit fields: %s", raw)
		}
	}
}
