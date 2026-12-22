package hub

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A copy whose driver is gone is started again from its source. A source
// that is online but no longer holds the image is unavailable: it never
// sent, so this is not PEER_SOURCE_DISCONNECTED, and since it is online it
// is not PEER_TRANSFER_INTERRUPTED either (ADR 0127 decision 5).
//
// go test ./internal/server/hub -run '^TestTakingOverAnImageCopyFromASourceWithoutTheImageIsSourceUnavailable$' -count=1
func TestTakingOverAnImageCopyFromASourceWithoutTheImageIsSourceUnavailable(t *testing.T) {
	h, image, source, target, agents := orphanedImageCopy(t, "takeover_source_lost_image")
	if _, err := h.store.UpsertImageNode(&store.ImageNode{ImageID: image.ID, NodeID: source.ID, State: store.ImageStateAbsent}); err != nil {
		t.Fatal(err)
	}
	agents.connect(h, target, "target")
	agents.connect(h, source, "source")
	if _, err := h.SyncImageFromRate(context.Background(), image.ID, target.UUID, source.UUID, 0); err == nil {
		t.Fatal("a start from a source without the image succeeded")
	}
	row, err := h.store.ImageNode(image.ID, target.ID)
	if err != nil || row.State != store.ImageStateFailed || row.TransferErrorCode != messages.ErrorPeerSourceUnavailable || row.LastTransferID != "gone-driver" {
		t.Fatalf("row = %+v err=%v, want failed %s", row, err, messages.ErrorPeerSourceUnavailable)
	}
}

// relayBusyImageAgents answers like agents whose source cannot dial the
// target, so the copy needs the relay, which is busy: listen succeeds, send
// reports a direct dial failure.
func relayBusyImageAgents(t *testing.T, h *Hub, node *store.Node) {
	t.Helper()
	s := newSession(h, nil, nil)
	s.NodeUUID = node.UUID
	s.caps = []string{proto.CapPeerRelayV1}
	data, _ := yamuxPairData(t)
	s.attachData(data)
	s.sendFn = func(kind string, id uint64, value any) error {
		request, ok := value.(rpcRequest)
		if !ok {
			return nil
		}
		var response rpcResponse
		switch request.Method {
		case proto.RPCImageSyncListen:
			response.Result = json.RawMessage(`{"endpoints":["192.0.2.2:12001"],"fingerprint":"fixture-fingerprint"}`)
		case proto.RPCImageSyncSend:
			response.Result = json.RawMessage(`{"direct_dial_error":"dial tcp 192.0.2.2:12001: connect: connection refused"}`)
		default:
			response.Result = json.RawMessage(`{"status":"not_running"}`)
		}
		body, _ := json.Marshal(response)
		go s.dispatchRPCResp(proto.Envelope{T: proto.TRPCResp, ID: id, D: body})
		return nil
	}
	h.mu.Lock()
	h.sessions[node.UUID] = s
	h.mu.Unlock()
}

// Between two relay-busy attempts of an image copy, a source that went away
// is PEER_SOURCE_UNAVAILABLE (it never sent) and a target that went away is
// NODE_OFFLINE on the target's row (ADR 0127 decision 5).
//
// go test ./internal/server/hub -run '^TestImageCopyEndpointGoneBetweenRelayBusyAttemptsRecordsWhichOne$' -count=1
func TestImageCopyEndpointGoneBetweenRelayBusyAttemptsRecordsWhichOne(t *testing.T) {
	for _, c := range []struct {
		gone, code string
	}{
		{gone: "source", code: messages.ErrorPeerSourceUnavailable},
		{gone: "target", code: messages.ErrorNodeOffline},
	} {
		t.Run(c.gone, func(t *testing.T) {
			h, image, source, target := imageStallFixture(t, "relay_busy_gone_"+c.gone)
			h.SetNetworks(imageEpochNetworks{})
			if _, err := h.store.UpsertImageNode(&store.ImageNode{ImageID: image.ID, NodeID: source.ID, State: store.ImageStatePresent, SizeBytes: 42}); err != nil {
				t.Fatal(err)
			}
			relayBusyImageAgents(t, h, source)
			relayBusyImageAgents(t, h, target)
			// Another relayed transfer holds the source, so the relay answers busy.
			shortenPeerRelayQueue(h, 20*time.Millisecond)
			held, err := h.peerManager().acquire(context.Background(), "held", source.UUID, "another", 0)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(held.release)
			if _, err := h.SyncImageFromRate(context.Background(), image.ID, target.UUID, source.UUID, 0); err != nil {
				t.Fatal(err)
			}
			waitImageRow(t, h, image.ID, target.ID, "waiting for the relay", func(r *store.ImageNode) bool {
				return r.TransferErrorCode == messages.ErrorPeerRelayBusy
			})
			gone := map[string]*store.Node{"source": source, "target": target}[c.gone]
			h.mu.Lock()
			delete(h.sessions, gone.UUID)
			h.mu.Unlock()
			row := waitImageRow(t, h, image.ID, target.ID, "copy ended", func(r *store.ImageNode) bool { return r.State == store.ImageStateFailed })
			if row.TransferErrorCode != c.code {
				t.Fatalf("row = code %q message %q, want %s", row.TransferErrorCode, row.Message, c.code)
			}
		})
	}
}
