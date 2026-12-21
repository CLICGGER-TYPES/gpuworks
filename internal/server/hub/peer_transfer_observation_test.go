package hub

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/prepobs"
)

func TestPeerTransferObservationUsesExistingSinksWithoutLockOrIdentityLabels(t *testing.T) {
	h := newTestHub(t)
	var logs []proto.LogLine
	var samples []proto.MetricSample
	h.SetSinks(func(_ string, batch []proto.MetricSample) {
		h.PeerTransferSnapshot()
		samples = append(samples, batch...)
	}, func(_ string, batch []proto.LogLine) { h.PeerTransferSnapshot(); logs = append(logs, batch...) })
	_, finish := h.beginObservedPeerTransfer(context.Background(), prepobs.PeerTransferSpec{TransferID: "needle", Kind: "model", Operation: "copy", SourceNodeUUID: "src", TargetNodeUUID: "dst"})
	h.updatePeerTransfer("needle", "relay", "forwarding", "", "direct_dial_failed")
	finish(errors.New("no verified ACK"), false)
	_, probeFinish := h.beginObservedPeerTransfer(context.Background(), prepobs.PeerTransferSpec{TransferID: "probe", Kind: "image", Operation: "probe"})
	probeFinish(nil, false)
	h.samplePeerTransferMetrics()
	view := h.PeerTransferSnapshot()
	if view.Totals.PeerConfirmed != 0 || view.Totals.Failed != 1 || view.Totals.ProbeOK != 1 {
		t.Fatalf("incorrect completion accounting: %+v", view.Totals)
	}
	if len(logs) != 4 || len(samples) != 15 {
		t.Fatalf("logs=%d metrics=%d", len(logs), len(samples))
	}
	var event map[string]any
	if err := json.Unmarshal([]byte(logs[1].Line), &event); err != nil {
		t.Fatal(err)
	}
	if logs[1].Source != "server" || logs[1].Level != "info" || event["transfer_id"] != "needle" || event["event"] != "failed" || event["transport"] != "relay" {
		t.Fatalf("event=%+v log=%+v", event, logs[1])
	}
	for _, s := range samples {
		if s.Labels["node"] != "server" {
			t.Fatalf("node label missing: %+v", s)
		}
		for k := range s.Labels {
			if k != "node" && k != "direction" && k != "outcome" {
				t.Fatalf("unbounded label: %+v", s)
			}
		}
	}
}
