package hub

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestHubAccessAddressVerifyBusyAndStatus(t *testing.T) {
	h := newTestHub(t)
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	var statusGot proto.AccessAddressStatus
	h.SetAccessAddressHooks(&AccessAddressHooks{
		VerifyProof: func(req proto.AccessAddressVerifyRequest) proto.AccessAddressVerifyResult {
			started <- struct{}{}
			<-release
			return proto.AccessAddressVerifyResult{OK: req.Nonce == "ok-nonce"}
		},
		OnStatus: func(_ string, st proto.AccessAddressStatus) {
			statusGot = st
		},
	})

	var mu sync.Mutex
	replies := map[uint64]proto.AccessAddressVerifyResult{}
	repliedCh := make(chan uint64, 4)
	s := &Session{
		hub:      h,
		NodeUUID: "node-1",
		sendFn: func(tp string, id uint64, d any) error {
			if tp == proto.TAccessAddressVerifyResult {
				mu.Lock()
				replies[id] = d.(proto.AccessAddressVerifyResult)
				mu.Unlock()
				repliedCh <- id
			}
			return nil
		},
	}

	raw1, _ := json.Marshal(proto.AccessAddressVerifyRequest{URL: "https://vip:8443", Nonce: "ok-nonce", Proof: json.RawMessage(`{}`)})
	raw2, _ := json.Marshal(proto.AccessAddressVerifyRequest{URL: "https://vip:8443", Nonce: "second", Proof: json.RawMessage(`{}`)})
	s.handle(proto.Envelope{T: proto.TAccessAddressVerify, ID: 10, D: raw1})
	<-started
	// Concurrent second verify must immediately return busy with its own ID.
	s.handle(proto.Envelope{T: proto.TAccessAddressVerify, ID: 11, D: raw2})
	select {
	case id := <-repliedCh:
		if id != 11 {
			t.Fatalf("first reply id = %d, want 11 (busy)", id)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for busy reply")
	}
	close(release)
	select {
	case id := <-repliedCh:
		if id != 10 {
			t.Fatalf("second reply id = %d, want 10", id)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for verify reply")
	}

	mu.Lock()
	if !replies[10].OK || replies[11].OK || replies[11].Reason != proto.AccessAddressReasonBusy {
		t.Fatalf("replies = %+v", replies)
	}
	mu.Unlock()

	// Status envelope updates session state and invokes callback.
	h.mu.Lock()
	h.sessions["node-1"] = s
	h.mu.Unlock()
	rawSt, _ := json.Marshal(proto.AccessAddressStatus{
		URL:    "https://vip:8443",
		State:  proto.AccessAddressNodeProbeFailed,
		Code:   proto.ErrorAgentAccessAddressProbeFailed,
		Reason: proto.AccessAddressReasonTimeout,
	})
	s.handle(proto.Envelope{T: proto.TAccessAddressStatus, D: rawSt})
	if statusGot.Code != proto.ErrorAgentAccessAddressProbeFailed {
		t.Fatalf("OnStatus = %+v", statusGot)
	}
	if got := h.AccessAddressStatus("node-1"); got == nil || got.Reason != proto.AccessAddressReasonTimeout {
		t.Fatalf("AccessAddressStatus = %+v", got)
	}
}

func TestHubRecordHandshakeUpdatesServerURLOnlyWhenMatchingAccessAddress(t *testing.T) {
	h := newTestHub(t)
	node, _, err := h.store.CreateNodePending("gpu-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.DB().Model(&store.Node{}).Where("uuid = ?", node.UUID).Update("server_url", "https://old.example:8443").Error; err != nil {
		t.Fatal(err)
	}
	node, _ = h.store.NodeByUUID(node.UUID)
	h.SetAccessAddressHooks(&AccessAddressHooks{
		ActiveURL: func() string { return "https://vip.example:8443" },
		DesiredFor: func(nodeUUID, dialedURL string, caps []string, _ *proto.AccessAddressStatus) *proto.AccessAddress {
			return &proto.AccessAddress{State: proto.AccessAddressStateSet, URL: "https://vip.example:8443"}
		},
	})

	s := &Session{hub: h, NodeUUID: node.UUID, remote: "10.0.0.5:40000"}
	// Dialing a non-matching address leaves stored server_url unchanged.
	s.recordHandshakeFacts(node, proto.Hello{Version: "v1", ConnectMode: "agent_dial", ServerURL: "https://other.example:8443"})
	got, _ := h.store.NodeByUUID(node.UUID)
	if got.ServerURL != "https://old.example:8443" {
		t.Fatalf("non-matching hello overwrote server_url: %q", got.ServerURL)
	}

	// Dialing the saved access address (even with mixed-case scheme/host) updates
	// node.ServerURL inside the handshake write canonically.
	s.recordHandshakeFacts(got, proto.Hello{Version: "v1", ConnectMode: "agent_dial", ServerURL: "HTTPS://VIP.EXAMPLE:8443/"})
	got, _ = h.store.NodeByUUID(node.UUID)
	if got.ServerURL != "https://vip.example:8443" {
		t.Fatalf("matching hello did not update server_url: %q", got.ServerURL)
	}

	// Capable agent receives Registered.AccessAddress; old agent without cap gets nil.
	s.caps = []string{proto.CapAccessAddress}
	if d := s.onAccessAddressHandshake(got, proto.Hello{Caps: s.caps}); d == nil || d.URL != "https://vip.example:8443" {
		t.Fatalf("capable agent desired = %+v", d)
	}
	s.caps = []string{"sysinfo"}
	if d := s.onAccessAddressHandshake(got, proto.Hello{Caps: s.caps}); d != nil {
		t.Fatalf("legacy agent without cap got desired = %+v, want nil", d)
	}
}
