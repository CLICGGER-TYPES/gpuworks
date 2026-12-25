package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A peer sync the hub ended with an outcome code parks the row with that code
// and the hub's text as its fallback; a failure without one parks it with
// PEER_TRANSFER_FAILED and the text (GWKS-859, GWKS-909, GWKS-1016).
//
// go test ./internal/server/controller -run '^TestFailedPeerSyncRecordsTheCopysOutcomeCode$' -count=1
func TestFailedPeerSyncRecordsTheCopysOutcomeCode(t *testing.T) {
	for _, tc := range []struct {
		name, code, message string
		err                 error
	}{
		{name: "source session ended", code: messages.ErrorPeerSourceDisconnected, message: "send peer model archive: node session closed: src",
			err: fmt.Errorf("send peer model archive: %w", messages.PeerSourceDisconnected(errors.New("node session closed: src")))},
		{name: "direct dial failed", code: messages.ErrorPeerDirectConnectFailed, message: "send peer model archive: direct peer connection failed: i/o timeout",
			err: fmt.Errorf("send peer model archive: %w", messages.PeerDirectConnectFailed("i/o timeout"))},
		{name: "source gone between relay-busy retries", code: messages.ErrorPeerSourceUnavailable, message: "selected source is no longer available",
			err: messages.PeerSourceUnavailable("selected source is no longer available")},
		{name: "no shared storage-sync network on retry", code: messages.ErrorPeerSourceUnavailable, message: "src and dst share no network that may carry storage sync",
			err: messages.NewProductError(messages.ErrorNoStoragePath, "src and dst share no network that may carry storage sync", map[string]any{"source": "src", "target": "dst"})},
		{name: "target offline between relay-busy retries", code: messages.ErrorNodeOffline, message: "target node is offline",
			err: messages.PeerTargetOffline()},
		{name: "unexpected", code: messages.ErrorPeerTransferFailed, message: "send peer model archive: target reset",
			err: errors.New("send peer model archive: target reset")},
		{name: "refusal with a code of its own", code: messages.ErrorPeerTransferFailed, message: "send peer model archive: storage is remounting",
			err: fmt.Errorf("send peer model archive: %w", messages.NewProductError("STORAGE_REMOUNTING", "storage is remounting", nil))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, model, src, dst, _ := setupModelSyncController(t)
			const transfer = "peer-failure-code"
			if err := st.BeginModelSync(store.FileRef{ModelID: model.ID, NodeID: dst.ID}, src.ID, transfer, 12); err != nil {
				t.Fatal(err)
			}
			mf, err := st.ModelFileByModelNode(model.ID, dst.ID)
			if err != nil {
				t.Fatal(err)
			}
			c := New(st, &modelSyncHub{copyErr: tc.err}, nil)
			key := store.ModelFileKey(mf.ID)
			run := &modelSyncRun{transferID: transfer, cancel: func() {}}
			c.syncs.register(key, run)
			c.runModelSync(context.Background(), key, run, peerSource{node: src, path: "/models/Qwen3", sizeBytes: 12}, dst, mf, netplan.StoragePath{})
			got, err := st.ModelFileByModelNode(model.ID, dst.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != "download_required" || got.TransferErrorCode != tc.code || got.Message != tc.message {
				t.Fatalf("row = state %q code %q message %q, want download_required %q %q", got.State, got.TransferErrorCode, got.Message, tc.code, tc.message)
			}
		})
	}
}

// A target's own cause stays on the row when the source's refusal for its
// own copy returns before the target's report has been routed to the
// controller (the run is still registered and takes its ordinary ending):
// the row is parked for a retry with the target's code and reason, as when
// the copy returns any other error there. A target that only saw the archive
// stop gives way to the source's account (ADR 0127 decision 5, GWKS-1060).
//
// go test ./internal/server/controller -run '^TestASourceRefusalDoesNotReplaceTheTargetsOwnCause$' -count=1
func TestASourceRefusalDoesNotReplaceTheTargetsOwnCause(t *testing.T) {
	const sourceText = "stream model archive: open /models/Qwen3/model-2.safetensors: no such file or directory"
	agent := &proto.RPCError{Code: proto.ErrorPeerSourceReadFailed, Message: sourceText, Params: map[string]any{"reason": sourceText}}
	refusal := fmt.Errorf("send peer model archive: %w", messages.WrapProductError(agent.Code, agent.Message, agent.Params, agent))
	for _, tc := range []struct {
		name, reported, text string
		wantCode, wantText   string
	}{
		{"the target knows its own cause", proto.ErrorPeerTargetDiskFull, "no space left on device", proto.ErrorPeerTargetDiskFull, "no space left on device"},
		{"the target only saw the archive stop", proto.ErrorPeerReceiveInterrupted, "the archive stopped arriving", proto.ErrorPeerSourceReadFailed, "send peer model archive: " + sourceText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, model, src, dst, _ := setupModelSyncController(t)
			const transfer = "target-cause-first"
			if err := st.BeginModelSync(store.FileRef{ModelID: model.ID, NodeID: dst.ID}, src.ID, transfer, 12); err != nil {
				t.Fatal(err)
			}
			mf, err := st.ModelFileByModelNode(model.ID, dst.ID)
			if err != nil {
				t.Fatal(err)
			}
			key := store.ModelFileKey(mf.ID)
			hub := &modelSyncHub{copyFn: func(context.Context, proto.ModelSyncCopyRequest) (proto.ModelSyncCopyResult, error) {
				// The target's report is applied while the send is out;
				// its event has not reached the controller yet.
				if err := st.UpdateModelFileStatus(dst.ID, proto.ModelFileStatus{Key: key, State: proto.MFFailed, TransferID: transfer, Acquisition: proto.ModelAcquirePeer, Message: tc.text, TransferErrorCode: tc.reported}); err != nil {
					t.Error(err)
				}
				return proto.ModelSyncCopyResult{TransferID: transfer}, refusal
			}}
			c := New(st, hub, nil)
			run := &modelSyncRun{transferID: transfer, cancel: func() {}}
			c.syncs.register(key, run)
			c.runModelSync(context.Background(), key, run, peerSource{node: src, path: "/models/Qwen3", sizeBytes: 12}, dst, mf, netplan.StoragePath{})
			got, err := st.ModelFileByModelNode(model.ID, dst.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != proto.MFDownloadRequired || got.TransferErrorCode != tc.wantCode || got.Message != tc.wantText {
				t.Fatalf("row = state %q code %q message %q, want download_required %q %q", got.State, got.TransferErrorCode, got.Message, tc.wantCode, tc.wantText)
			}
		})
	}
}
