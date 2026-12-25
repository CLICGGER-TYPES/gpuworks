package imagetransfer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/prepobs"
)

const modelSendFailedPrefix = "send peer model archive"

type modelSyncCall func(context.Context, string, string, any, bool) (json.RawMessage, error)

// CopyModelPath prefers direct transfer and can relay authorized TLS bytes on
// independent data lanes when both agents support it.
func (s *Service) CopyModelPath(ctx context.Context, req proto.ModelSyncCopyRequest) (proto.ModelSyncCopyResult, error) {
	if !s.transport.Online(req.SourceNodeUUID) {
		return proto.ModelSyncCopyResult{}, errors.New("source node not connected: " + req.SourceNodeUUID)
	}
	if !s.transport.Online(req.TargetNodeUUID) {
		return proto.ModelSyncCopyResult{}, errors.New("target node not connected: " + req.TargetNodeUUID)
	}
	if req.TransferID == "" {
		req.TransferID = auth.NewUUID()
	}
	relay := s.transport.ArchiveRelayFor(req.SourceNodeUUID, req.TargetNodeUUID, "model", req.TransferID, func() {
		_ = s.store.MarkModelSyncWaiting(req.Key, req.TransferID, "Peer relay is busy; waiting to retry the same source.", messages.ErrorPeerRelayBusy)
	})
	return s.CopyModelPathWithRelay(ctx, req, relay)
}

// CopyModelPathWithRelay runs CopyModelPath with an explicit relay callback
// (nil disables relay fallback).
func (s *Service) CopyModelPathWithRelay(ctx context.Context, req proto.ModelSyncCopyRequest, relay ArchiveRelay) (proto.ModelSyncCopyResult, error) {
	ctx, finish := s.transport.BeginObservedPeerTransfer(ctx, prepobs.PeerTransferSpec{
		TransferID: req.TransferID, Kind: "model", Operation: "copy",
		SourceNodeUUID: req.SourceNodeUUID, TargetNodeUUID: req.TargetNodeUUID, ResourceKey: req.Key,
	})
	result, err := coordinateModelCopy(ctx, req, auth.NewToken(32), s.modelSyncCallKeepingSourceAccount(req), relay)
	if err != nil {
		s.keepModelSourceAccount(req, err, boundedSendFailure(err.Error()))
	}
	finish(err, result.InProgress)
	return result, err
}

// ProbeModelPath probes direct or relayed connectivity between source and target.
func (s *Service) ProbeModelPath(ctx context.Context, req proto.ModelSyncCopyRequest) error {
	if req.TransferID == "" {
		req.TransferID = auth.NewUUID()
	}
	ctx, finish := s.transport.BeginObservedPeerTransfer(ctx, prepobs.PeerTransferSpec{
		TransferID: req.TransferID, Kind: "model", Operation: "probe",
		SourceNodeUUID: req.SourceNodeUUID, TargetNodeUUID: req.TargetNodeUUID, ResourceKey: req.Key,
	})
	for _, uuid := range []string{req.TargetNodeUUID, req.SourceNodeUUID} {
		if !s.transport.Online(uuid) {
			err := s.transport.NodeNotConnectedErr(uuid)
			finish(err, false)
			return err
		}
	}
	relay := s.transport.ArchiveRelayFor(req.SourceNodeUUID, req.TargetNodeUUID, "model", req.TransferID, nil)
	result, err := coordinateModelCopyProbe(ctx, req, auth.NewToken(32), s.transport.CallNodeForTransfer, relay)
	finish(err, result.InProgress)
	return err
}

// StopModelSync cancels any in-flight relay lease and asks nodeUUID to stop the
// model sync receiver/sender for transferID.
func (s *Service) StopModelSync(ctx context.Context, nodeUUID, key, transferID string) error {
	s.transport.CancelPeerTransfer(transferID)
	_, err := s.transport.CallNode(ctx, nodeUUID, proto.RPCModelSyncStop, proto.ModelSyncStopParams{Key: key, TransferID: transferID})
	return err
}

func (s *Service) modelSyncCallKeepingSourceAccount(req proto.ModelSyncCopyRequest) modelSyncCall {
	return func(ctx context.Context, uuid, method string, params any, long bool) (json.RawMessage, error) {
		if method != proto.RPCModelSyncSend || uuid != req.SourceNodeUUID || !long {
			return s.transport.CallNodeForTransfer(ctx, uuid, method, params, long)
		}
		return s.transport.CallNodeLongWithTail(ctx, uuid, method, params, s.getModelSourceAccountTail(), func(refusal error) {
			s.keepModelSourceAccount(req, refusal, boundedSendFailure(modelSendFailedPrefix+": "+refusal.Error()))
		})
	}
}

func (s *Service) keepModelSourceAccount(req proto.ModelSyncCopyRequest, err error, message string) {
	code := messages.PeerSourceRefusalCode(err)
	if code == "" {
		return
	}
	_, done, ok := s.transport.BeginSessionWork()
	if !ok {
		return
	}
	defer done()
	_ = s.store.KeepModelSourceAccount(req.Key, req.TransferID, message, code)
}

// KeepModelSourceAccount records a source-side refusal code on a model copy row
// when the target reported failure without a cause of its own.
func (s *Service) KeepModelSourceAccount(req proto.ModelSyncCopyRequest, err error, message string) {
	s.keepModelSourceAccount(req, err, message)
}

func coordinateModelCopyProbe(ctx context.Context, req proto.ModelSyncCopyRequest, token string, call modelSyncCall, relays ...ArchiveRelay) (proto.ModelSyncCopyResult, error) {
	req.TransferID = strings.TrimSpace(req.TransferID)
	if req.TransferID == "" {
		req.TransferID = auth.NewUUID()
	}
	listenRaw, err := call(ctx, req.TargetNodeUUID, proto.RPCModelSyncListen, proto.ModelSyncListenParams{
		TransferID: req.TransferID, Key: req.Key, TargetPath: req.TargetPath, Token: token,
		BindIP: req.TargetIP, ExpectedFileBytes: req.ExpectedFileBytes, StorageID: req.TargetStorageID,
	}, true)
	if err != nil {
		return proto.ModelSyncCopyResult{TransferID: req.TransferID}, fmt.Errorf("start target model receiver: %w", err)
	}
	var listen proto.ModelSyncListenResult
	if err := json.Unmarshal(listenRaw, &listen); err != nil {
		return proto.ModelSyncCopyResult{TransferID: req.TransferID}, err
	}
	if listen.InProgress {
		return proto.ModelSyncCopyResult{TransferID: listen.TransferID, InProgress: true}, errors.New("target model receiver already has an active transfer")
	}
	if len(listen.Endpoints) == 0 || listen.Fingerprint == "" {
		return proto.ModelSyncCopyResult{TransferID: req.TransferID}, errors.New("target model receiver returned no endpoint or fingerprint")
	}
	_, transport, err := sendPeerArchive(ctx, req.SourceNodeUUID, proto.RPCModelSyncProbe, req.TransferID, proto.ModelSyncSendParams{
		TransferID: req.TransferID, Token: token, Endpoints: listen.Endpoints, Fingerprint: listen.Fingerprint,
		SourceIP: req.SourceIP, ReportPhase: true, AllowRelay: relayEnabled(req.AllowRelay, relays),
	}, false, req.AllowRelay, call, relays)
	stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = call(stopCtx, req.TargetNodeUUID, proto.RPCModelSyncStop, proto.ModelSyncStopParams{TransferID: req.TransferID, Key: req.Key}, false)
	if err != nil {
		return proto.ModelSyncCopyResult{TransferID: req.TransferID}, fmt.Errorf("source node cannot connect to target: %w", err)
	}
	return proto.ModelSyncCopyResult{TransferID: req.TransferID, Transport: transport}, nil
}

func coordinateModelCopy(ctx context.Context, req proto.ModelSyncCopyRequest, token string, call modelSyncCall, relays ...ArchiveRelay) (proto.ModelSyncCopyResult, error) {
	req.TransferID = strings.TrimSpace(req.TransferID)
	if req.TransferID == "" {
		req.TransferID = auth.NewUUID()
	}
	if req.Key == "" || req.SourceNodeUUID == "" || req.SourcePath == "" || req.TargetNodeUUID == "" || req.TargetPath == "" {
		return proto.ModelSyncCopyResult{}, errors.New("model sync copy request is incomplete")
	}
	if token == "" {
		return proto.ModelSyncCopyResult{}, errors.New("generate model sync token")
	}
	stop := func() {
		if ctx.Err() != nil {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = call(cleanupCtx, req.TargetNodeUUID, proto.RPCModelSyncStop, proto.ModelSyncStopParams{
			TransferID: req.TransferID, Key: req.Key,
		}, false)
	}
	listenRaw, err := call(ctx, req.TargetNodeUUID, proto.RPCModelSyncListen, proto.ModelSyncListenParams{
		TransferID: req.TransferID, Key: req.Key, TargetPath: req.TargetPath, Token: token,
		BindIP: req.TargetIP, ExpectedFileBytes: req.ExpectedFileBytes, StorageID: req.TargetStorageID,
	}, true)
	if err != nil {
		stop()
		return proto.ModelSyncCopyResult{TransferID: req.TransferID}, fmt.Errorf("start target model receiver: %w", messages.PeerRemountRefused(true, err))
	}
	var listen proto.ModelSyncListenResult
	if err := json.Unmarshal(listenRaw, &listen); err != nil {
		stop()
		return proto.ModelSyncCopyResult{TransferID: req.TransferID}, fmt.Errorf("decode target model receiver: %w", err)
	}
	if listen.InProgress {
		if listen.TransferID != "" {
			req.TransferID = listen.TransferID
		}
		return proto.ModelSyncCopyResult{TransferID: req.TransferID, InProgress: true}, nil
	}
	if len(listen.Endpoints) == 0 || listen.Fingerprint == "" {
		stop()
		return proto.ModelSyncCopyResult{TransferID: req.TransferID}, errors.New("target model receiver returned no endpoint or fingerprint")
	}
	sendRaw, transport, err := sendPeerArchive(ctx, req.SourceNodeUUID, proto.RPCModelSyncSend, req.TransferID, proto.ModelSyncSendParams{
		TransferID: req.TransferID, SourcePath: req.SourcePath, Token: token,
		Endpoints: listen.Endpoints, Fingerprint: listen.Fingerprint,
		RateLimitKBs: req.RateLimitKBs, SourceIP: req.SourceIP, ReportPhase: true, AllowRelay: relayEnabled(req.AllowRelay, relays),
	}, true, req.AllowRelay, call, relays)
	if err != nil {
		stop()
		return proto.ModelSyncCopyResult{TransferID: req.TransferID}, fmt.Errorf(modelSendFailedPrefix+": %w", messages.PeerRemountRefused(false, err))
	}
	var sent proto.ModelSyncTransferResult
	if err := json.Unmarshal(sendRaw, &sent); err != nil {
		stop()
		return proto.ModelSyncCopyResult{TransferID: req.TransferID}, fmt.Errorf("decode peer model confirmation: %w", err)
	}
	if sent.Bytes <= 0 || len(sent.SHA256) != 64 {
		stop()
		return proto.ModelSyncCopyResult{TransferID: req.TransferID}, errors.New("peer model confirmation is incomplete")
	}
	return proto.ModelSyncCopyResult{TransferID: req.TransferID, Bytes: sent.Bytes, SHA256: sent.SHA256, Transport: transport}, nil
}

func relayEnabled(allowed bool, relays []ArchiveRelay) bool {
	return allowed && len(relays) > 0 && relays[0] != nil
}

// sendPeerArchive asks the source to send and classifies source session end or
// direct-dial failures with their stable outcome codes.
func sendPeerArchive(ctx context.Context, source, method, transferID string, params any, long, allowed bool, call modelSyncCall, relays []ArchiveRelay) (json.RawMessage, string, error) {
	raw, transport, err := sendPeerArchiveVia(ctx, source, method, transferID, params, long, allowed, call, relays)
	var ended interface{ SessionEndedNodeUUID() string }
	if errors.As(err, &ended) && ended.SessionEndedNodeUUID() == source {
		return nil, "", messages.PeerSourceDisconnected(err)
	}
	return raw, transport, err
}

func sendPeerArchiveVia(ctx context.Context, source, method, transferID string, params any, long, allowed bool, call modelSyncCall, relays []ArchiveRelay) (json.RawMessage, string, error) {
	raw, err := call(ctx, source, method, params, long)
	if err != nil {
		return nil, "", err
	}
	var result proto.ModelSyncTransferResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, "", err
	}
	if result.DirectDialError == "" {
		return raw, "direct", nil
	}
	if !relayEnabled(allowed, relays) {
		return nil, "", messages.PeerDirectConnectFailed(result.DirectDialError)
	}
	raw, err = relays[0](ctx, method, transferID, params)
	if err != nil {
		return nil, "", fmt.Errorf("relay peer connection: %w", err)
	}
	var confirmed proto.ModelSyncTransferResult
	if err := json.Unmarshal(raw, &confirmed); err != nil {
		return nil, "", err
	}
	if confirmed.DirectDialError != "" {
		return nil, "", errors.New("relay returned a direct dial failure")
	}
	return raw, "relay", nil
}

func boundedSendFailure(message string) string {
	if len(message) > 480 {
		message = message[:480]
		for !utf8.ValidString(message) {
			message = message[:len(message)-1]
		}
	}
	return message
}
