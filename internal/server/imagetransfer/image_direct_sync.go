package imagetransfer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/prepobs"
)

func (s *Service) CopyImagePath(ctx context.Context, req proto.ImageSyncCopyRequest) (proto.ImageSyncCopyResult, error) {
	return s.copyImagePath(ctx, req, nil)
}

func (s *Service) copyImagePath(ctx context.Context, req proto.ImageSyncCopyRequest, onBusy func()) (proto.ImageSyncCopyResult, error) {
	if !s.transport.Online(strings.TrimSpace(req.SourceNodeUUID)) {
		return proto.ImageSyncCopyResult{}, fmt.Errorf("source node is offline: %s", req.SourceNodeUUID)
	}
	if !s.transport.Online(strings.TrimSpace(req.TargetNodeUUID)) {
		return proto.ImageSyncCopyResult{}, fmt.Errorf("target node is offline: %s", req.TargetNodeUUID)
	}
	if req.TransferID == "" {
		req.TransferID = auth.NewUUID()
	}
	ctx, finish := s.transport.BeginObservedPeerTransfer(ctx, prepobs.PeerTransferSpec{
		TransferID: req.TransferID, Kind: "image", Operation: "copy",
		SourceNodeUUID: req.SourceNodeUUID, TargetNodeUUID: req.TargetNodeUUID, ResourceKey: req.ImageRef,
	})
	relay := s.transport.ArchiveRelayFor(req.SourceNodeUUID, req.TargetNodeUUID, "image", req.TransferID, onBusy)
	result, err := coordinateImageCopy(ctx, req, auth.NewToken(32), s.transport.CallNodeForTransfer, false, relay)
	finish(err, result.InProgress)
	return result, err
}

// ProbeImagePath creates a short-lived receiver, performs the real TLS/token
// handshake from the selected source, then tears the receiver down. No image
// bytes are sent and no image ledger row is created.
func (s *Service) ProbeImagePath(ctx context.Context, imageID uint, targetUUID, sourceUUID string) error {
	_, err := s.ProbeImagePathResult(ctx, imageID, targetUUID, sourceUUID)
	return err
}

func (s *Service) ProbeImagePathResult(ctx context.Context, imageID uint, targetUUID, sourceUUID string) (proto.ImageSyncCopyResult, error) {
	image, err := s.store.GetImage(imageID)
	if err != nil {
		return proto.ImageSyncCopyResult{}, err
	}
	target, err := s.store.NodeByUUID(targetUUID)
	if err != nil {
		return proto.ImageSyncCopyResult{}, err
	}
	sourceNode, err := s.store.NodeByUUID(sourceUUID)
	if err != nil {
		return proto.ImageSyncCopyResult{}, err
	}
	if !s.transport.Online(targetUUID) {
		return proto.ImageSyncCopyResult{}, s.transport.NodeNotConnectedErr(targetUUID)
	}
	if !s.transport.Online(sourceUUID) {
		return proto.ImageSyncCopyResult{}, s.transport.NodeNotConnectedErr(sourceUUID)
	}
	sourceRow, err := s.store.ImageNode(image.ID, sourceNode.ID)
	if err != nil {
		return proto.ImageSyncCopyResult{}, err
	}
	if sourceRow.State != ImageStatePresent {
		return proto.ImageSyncCopyResult{}, errors.New("selected source node does not have this image")
	}
	path, err := s.store.StoragePath(sourceNode, target)
	if err != nil {
		return proto.ImageSyncCopyResult{}, err
	}
	req := proto.ImageSyncCopyRequest{
		ImageRef: image.ImageRef, SourceNodeUUID: sourceUUID, TargetNodeUUID: targetUUID,
		SourceIP: path.SourceIP, TargetIP: path.TargetIP, ExpectedBytes: sourceRow.SizeBytes,
		AllowRelay: s.store.PeerRelayAllowed(sourceNode.ID, target.ID),
	}
	req.TransferID = auth.NewUUID()
	ctx, finish := s.transport.BeginObservedPeerTransfer(ctx, prepobs.PeerTransferSpec{
		TransferID: req.TransferID, Kind: "image", Operation: "probe",
		SourceNodeUUID: sourceUUID, TargetNodeUUID: targetUUID, ResourceKey: image.ImageRef,
	})
	relay := s.transport.ArchiveRelayFor(sourceUUID, targetUUID, "image", req.TransferID, nil)
	result, err := coordinateImageCopy(ctx, req, auth.NewToken(32), s.transport.CallNodeForTransfer, true, relay)
	finish(err, result.InProgress)
	return result, err
}

type imageSyncCall func(context.Context, string, string, any, bool) (json.RawMessage, error)

func coordinateImageCopy(ctx context.Context, req proto.ImageSyncCopyRequest, token string, call imageSyncCall, probe bool, relays ...ArchiveRelay) (proto.ImageSyncCopyResult, error) {
	req.TransferID = strings.TrimSpace(req.TransferID)
	if req.TransferID == "" {
		req.TransferID = auth.NewUUID()
	}
	if req.ImageRef == "" || req.SourceNodeUUID == "" || req.TargetNodeUUID == "" || req.SourceNodeUUID == req.TargetNodeUUID {
		return proto.ImageSyncCopyResult{}, errors.New("image sync copy request requires distinct source and target nodes")
	}
	if req.RateLimitKBs < 0 {
		return proto.ImageSyncCopyResult{}, errors.New("image sync rate limit must be non-negative")
	}
	listenRaw, err := call(ctx, req.TargetNodeUUID, proto.RPCImageSyncListen, proto.ImageSyncListenParams{
		TransferID: req.TransferID, ImageRef: req.ImageRef, Token: token,
		BindIP: req.TargetIP, ExpectedBytes: req.ExpectedBytes,
	}, false)
	if err != nil {
		return proto.ImageSyncCopyResult{TransferID: req.TransferID}, fmt.Errorf("start target image receiver: %w", err)
	}
	var listen proto.ImageSyncListenResult
	if err := json.Unmarshal(listenRaw, &listen); err != nil {
		return proto.ImageSyncCopyResult{TransferID: req.TransferID}, fmt.Errorf("decode target image receiver: %w", err)
	}
	if listen.InProgress {
		if probe {
			return proto.ImageSyncCopyResult{TransferID: listen.TransferID, InProgress: true}, errors.New("target image receiver already has an active transfer")
		}
		return proto.ImageSyncCopyResult{TransferID: listen.TransferID, InProgress: true}, nil
	}
	if len(listen.Endpoints) == 0 || listen.Fingerprint == "" {
		return proto.ImageSyncCopyResult{TransferID: req.TransferID}, errors.New("target image receiver returned no endpoint or fingerprint")
	}
	params := proto.ImageSyncSendParams{
		TransferID: req.TransferID, ImageRef: req.ImageRef, Token: token,
		Endpoints: listen.Endpoints, Fingerprint: listen.Fingerprint,
		RateLimitKBs: req.RateLimitKBs, SourceIP: req.SourceIP,
		ReportPhase: true, AllowRelay: relayEnabled(req.AllowRelay, relays),
	}
	if probe {
		_, transport, err := sendPeerArchive(ctx, req.SourceNodeUUID, proto.RPCImageSyncProbe, req.TransferID, params, false, req.AllowRelay, modelSyncCall(call), relays)
		stopImageReceiver(call, req.TargetNodeUUID, req.TransferID)
		if err != nil {
			return proto.ImageSyncCopyResult{TransferID: req.TransferID}, fmt.Errorf("source node cannot connect to target: %w", err)
		}
		return proto.ImageSyncCopyResult{TransferID: req.TransferID, Transport: transport}, nil
	}
	sendRaw, transport, err := sendPeerArchive(ctx, req.SourceNodeUUID, proto.RPCImageSyncSend, req.TransferID, params, true, req.AllowRelay, modelSyncCall(call), relays)
	if err != nil {
		// When ctx already ended (StopSessions or operator cancel, which sends
		// RPCImageSyncStop itself), do not block shutdown or tear down a
		// receiver the next leader can adopt.
		if ctx.Err() == nil {
			stopImageReceiver(call, req.TargetNodeUUID, req.TransferID)
		}
		return proto.ImageSyncCopyResult{TransferID: req.TransferID}, fmt.Errorf("send peer image archive: %w", err)
	}
	var sent proto.ImageSyncTransferResult
	if err := json.Unmarshal(sendRaw, &sent); err != nil {
		stopImageReceiver(call, req.TargetNodeUUID, req.TransferID)
		return proto.ImageSyncCopyResult{TransferID: req.TransferID}, fmt.Errorf("decode peer image confirmation: %w", err)
	}
	if sent.Bytes <= 0 || len(sent.SHA256) != 64 {
		stopImageReceiver(call, req.TargetNodeUUID, req.TransferID)
		return proto.ImageSyncCopyResult{TransferID: req.TransferID}, errors.New("peer image confirmation is incomplete")
	}
	return proto.ImageSyncCopyResult{TransferID: req.TransferID, Bytes: sent.Bytes, SHA256: sent.SHA256, Transport: transport}, nil
}

func stopImageReceiver(call imageSyncCall, target, transferID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = call(ctx, target, proto.RPCImageSyncStop, proto.ImageSyncStopParams{TransferID: transferID}, false)
}
