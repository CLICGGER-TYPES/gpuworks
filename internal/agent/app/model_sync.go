package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	agentmodelsync "gpuworks.ai/gpuworks/internal/agent/modelsync"
	"gpuworks.ai/gpuworks/internal/proto"
)

type activeModelSync struct {
	transferID string
	key        string
	target     string // the directory the transfer writes
	receiver   *agentmodelsync.Receiver
	canceled   atomic.Bool
	relayDone  chan struct{}
	// keptExisting is a transfer whose target already held the completed
	// copy it carried: the copy was kept and the archive discarded.
	keptExisting atomic.Bool
}

func (m *nodeModels) reportModelSyncStatus(active *activeModelSync, status proto.ModelFileStatus) {
	if !active.canceled.Load() {
		m.reportModelFile(status)
	}
}

func (m *nodeModels) rpcModelSyncListen(ctx context.Context, params json.RawMessage) (any, error) {
	var p proto.ModelSyncListenParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, peerRefusal(proto.ErrorPeerTransferFailed, err)
	}
	p.TransferID = strings.TrimSpace(p.TransferID)
	p.Key = strings.TrimSpace(p.Key)
	p.TargetPath = strings.TrimSpace(p.TargetPath)
	if p.TransferID == "" || p.Key == "" || p.TargetPath == "" || strings.TrimSpace(p.Token) == "" {
		return nil, peerRefusal(proto.ErrorPeerTransferFailed, errors.New("model sync listen requires transfer_id, key, target_path, and token"))
	}
	cleanTarget, err := proto.CleanModelSyncTargetPath(p.TargetPath)
	if err != nil {
		return nil, peerRefusal(proto.ErrorPeerTransferFailed, err)
	}
	p.TargetPath = cleanTarget
	// A model larger than the archive limit would be cut off only after its
	// limit's worth had crossed the network, so it is refused before listening.
	if !modelArchiveFits(p.ExpectedFileBytes) {
		return nil, peerRefusal(proto.ErrorPeerArchiveTooLarge, fmt.Errorf("model sync of %d bytes exceeds the %d-byte transfer limit", p.ExpectedFileBytes, modelArchiveHardLimit))
	}
	m.syncMu.Lock()
	if current := m.modelSyncs[p.Key]; current != nil {
		m.syncMu.Unlock()
		return proto.ModelSyncListenResult{InProgress: true, TransferID: current.transferID}, nil
	}
	m.syncMu.Unlock()

	bindHost, advertiseHosts, err := agentmodelsync.ListenAddrs(p.BindIP)
	if err != nil {
		return nil, peerRefusal(proto.ErrorPeerTransferFailed, err)
	}
	root, ready, err := m.storageRoot(proto.ModelFileTask{StorageID: p.StorageID})
	if err != nil {
		return nil, peerRefusal(proto.ErrorPeerTargetStorageUnavailable, err)
	}
	if !ready {
		return nil, peerRefusal(proto.ErrorPeerTargetStorageUnavailable, errors.New("the target storage is not ready on this node"))
	}
	absTarget, err := resolveStorageTarget(root, storageTarget{Rel: p.TargetPath})
	if err != nil {
		return nil, peerRefusal(proto.ErrorPeerTransferFailed, err)
	}
	// The receiver passes its mount point's gate before it registers in
	// modelSyncs, so a remount either counts it as in use or keeps it out
	// until the new mount is on (storages_remount.go).
	s := m.deps.storage()
	leave, err := s.enter(ctx, absTarget, remountWait)
	if err != nil {
		return nil, remountRefusal(err)
	}
	defer leave()
	if !s.backedFor(proto.ModelFileTask{StorageID: p.StorageID}) {
		return nil, peerRefusal(proto.ErrorPeerTargetStorageUnavailable, errors.New("the target storage is not mounted on this node any more"))
	}
	if p.ExpectedFileBytes > 0 {
		if err := m.checkDownloadSpace(p.StorageID, absTarget, p.ExpectedFileBytes); err != nil {
			return nil, peerRefusal(spaceRefusalCode(err), err)
		}
	}
	started := time.Now()
	active := &activeModelSync{transferID: p.TransferID, key: p.Key, target: absTarget}
	m.reportModelSyncStatus(active, proto.ModelFileStatus{
		Key: p.Key, State: proto.MFSyncing, Path: absTarget, BytesTotal: p.ExpectedFileBytes,
		TransferID: p.TransferID, Acquisition: proto.ModelAcquirePeer,
	})
	receiver, err := agentmodelsync.StartReceiver(context.Background(), agentmodelsync.ReceiveOptions{
		BindHost: bindHost, AdvertiseHosts: advertiseHosts, Token: p.Token,
		MaxBytes: modelArchiveLimit(p.ExpectedFileBytes),
		Receive: func(ctx context.Context, r io.Reader) error {
			kept, err := m.receiveModelArchiveAtomic(ctx, absTarget, r)
			active.keptExisting.Store(kept)
			return err
		},
		Progress: func(done int64) {
			seconds := time.Since(started).Seconds()
			var rate int64
			if seconds > 0 {
				rate = int64(float64(done) / seconds)
			}
			fileDone := done
			if p.ExpectedFileBytes > 0 && fileDone > p.ExpectedFileBytes {
				fileDone = p.ExpectedFileBytes
			}
			m.reportModelSyncStatus(active, proto.ModelFileStatus{
				Key: p.Key, State: proto.MFSyncing, Path: absTarget,
				BytesTotal: p.ExpectedFileBytes, BytesDone: fileDone, TransferBytesDone: done, RateBytesPerS: rate,
				TransferID: p.TransferID, Acquisition: proto.ModelAcquirePeer,
			})
		},
	})
	if err != nil {
		m.reportModelSyncStatus(active, proto.ModelFileStatus{
			Key: p.Key, State: proto.MFFailed, Path: absTarget, Message: boundedModelSyncMessage(err),
			TransferID: p.TransferID, Acquisition: proto.ModelAcquirePeer, TransferErrorCode: proto.ErrorPeerTransferFailed,
		})
		return nil, peerRefusal(proto.ErrorPeerTransferFailed, err)
	}
	active.receiver = receiver
	m.syncMu.Lock()
	if m.modelSyncs == nil {
		m.modelSyncs = map[string]*activeModelSync{}
	}
	if current := m.modelSyncs[p.Key]; current != nil {
		m.syncMu.Unlock()
		receiver.Stop()
		return proto.ModelSyncListenResult{InProgress: true, TransferID: current.transferID}, nil
	}
	m.modelSyncs[p.Key] = active
	m.syncMu.Unlock()
	go m.waitModelSync(active, p, absTarget)
	return proto.ModelSyncListenResult{Endpoints: receiver.Endpoints, Fingerprint: receiver.Fingerprint, TransferID: p.TransferID}, nil
}

func (m *nodeModels) waitModelSync(active *activeModelSync, p proto.ModelSyncListenParams, absTarget string) {
	defer func() {
		// Clean up before releasing the key so an old task cannot discard a retry.
		m.deps.progress().discard(modelFileProgressKey(p.Key))
		m.syncMu.Lock()
		if m.modelSyncs[p.Key] == active {
			delete(m.modelSyncs, p.Key)
		}
		m.syncMu.Unlock()
	}()
	result, err := active.receiver.Wait(context.Background())
	if active.canceled.Load() {
		return
	}
	if err != nil {
		m.reportModelSyncStatus(active, proto.ModelFileStatus{
			Key: p.Key, State: proto.MFFailed, Path: absTarget, Message: boundedModelSyncMessage(err),
			BytesTotal: p.ExpectedFileBytes, TransferID: p.TransferID, Acquisition: proto.ModelAcquirePeer,
			TransferErrorCode: modelReceiveFailureCode(err),
		})
		return
	}
	fileBytes, err := validateModelDir(absTarget)
	if err != nil {
		m.reportModelSyncStatus(active, proto.ModelFileStatus{
			Key: p.Key, State: proto.MFFailed, Path: absTarget, Message: boundedModelSyncMessage(err),
			TransferID: p.TransferID, Acquisition: proto.ModelAcquirePeer, TransferErrorCode: proto.ErrorPeerCopyInvalid,
		})
		return
	}
	// The message describes what is on disk: the archive's digest when the
	// received copy was installed, and that the copy already there was kept
	// when it was the same one (the archive's digest would describe bytes
	// that were discarded).
	message := fmt.Sprintf("peer sync verified: archive=%d sha256=%s", result.Bytes, result.SHA256)
	if active.keptExisting.Load() {
		message = fmt.Sprintf("peer sync verified: kept the identical completed copy already on this node; received archive=%d discarded", result.Bytes)
	}
	m.reportModelSyncStatus(active, proto.ModelFileStatus{
		Key: p.Key, State: proto.MFPresent, Path: absTarget,
		BytesTotal: fileBytes, BytesDone: fileBytes, TransferBytesDone: result.Bytes,
		Message:    message,
		TransferID: p.TransferID, Acquisition: proto.ModelAcquirePeer,
	})
}

func (m *nodeModels) rpcModelSyncSend(ctx context.Context, params json.RawMessage) (any, error) {
	return m.modelSyncSend(ctx, params, nil)
}

func (m *nodeModels) modelSyncSend(ctx context.Context, params json.RawMessage, raw net.Conn) (any, error) {
	var p proto.ModelSyncSendParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, peerRefusal(proto.ErrorPeerTransferFailed, err)
	}
	if strings.TrimSpace(p.SourcePath) == "" || strings.TrimSpace(p.Token) == "" || len(p.Endpoints) == 0 || strings.TrimSpace(p.Fingerprint) == "" {
		return nil, peerRefusal(proto.ErrorPeerTransferFailed, errors.New("model sync send parameters are incomplete"))
	}
	localIP, err := agentmodelsync.LocalIP(p.SourceIP)
	if err != nil {
		return nil, peerRefusal(proto.ErrorPeerTransferFailed, err)
	}
	transport := "direct"
	if raw != nil {
		transport = "relay"
	}
	observe := m.deps.phaseReporter(p.ReportPhase, p.TransferID, transport)
	// The sender passes the gate of the mount point it reads from before it
	// marks the read (storages_remount.go).
	s := m.deps.storage()
	leave, err := s.enter(ctx, p.SourcePath, remountWait)
	if err != nil {
		return nil, remountRefusal(err)
	}
	release := s.holdRead(p.SourcePath)
	leave()
	defer release()
	// A source whose copy is not there or not complete, or cannot be read,
	// says so before it connects to the target.
	if _, err := validateModelDir(m.resolveModelPath(p.SourcePath)); err != nil {
		return nil, peerRefusal(sourceCopyCheckCode(err), err)
	}
	writeArchive := func(w io.Writer) error {
		out := &archiveWriter{w: agentmodelsync.RateLimitedWriter(ctx, w, p.RateLimitKBs)}
		err := m.streamModelArchive(ctx, p.SourcePath, out)
		if sourceCopyFailed(ctx, err, out) {
			return &sourceCopyError{err: err, code: proto.ErrorPeerSourceReadFailed}
		}
		return err
	}
	var result agentmodelsync.Result
	if raw != nil {
		result, err = agentmodelsync.SendOnConnWithMagic(ctx, raw, p.Token, p.Fingerprint, "GPUWORKS-MODEL/1", writeArchive, observe)
	} else {
		result, err = agentmodelsync.Send(ctx, p.Endpoints, localIP, p.Token, p.Fingerprint, writeArchive, observe)
	}
	if err != nil {
		if p.AllowRelay && errors.Is(err, agentmodelsync.ErrDirectUnavailable) {
			return proto.ModelSyncTransferResult{DirectDialError: err.Error()}, nil
		}
		return nil, peerRefusal(peerSendFailureCode(err), err)
	}
	return proto.ModelSyncTransferResult{Bytes: result.Bytes, SHA256: result.SHA256}, nil
}

func (*nodeModels) rpcModelSyncProbe(ctx context.Context, params json.RawMessage) (any, error) {
	var p proto.ModelSyncSendParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	if strings.TrimSpace(p.Token) == "" || strings.TrimSpace(p.Fingerprint) == "" || len(p.Endpoints) == 0 {
		return nil, errors.New("model sync probe parameters are incomplete")
	}
	localIP, err := agentmodelsync.LocalIP(p.SourceIP)
	if err != nil {
		return nil, err
	}
	if err := agentmodelsync.Probe(ctx, p.Endpoints, localIP, p.Token, p.Fingerprint, "GPUWORKS-MODEL/1"); err != nil {
		if p.AllowRelay && errors.Is(err, agentmodelsync.ErrDirectUnavailable) {
			return proto.ModelSyncTransferResult{DirectDialError: err.Error()}, nil
		}
		return nil, fmt.Errorf("source node cannot connect to target direct address: %w", err)
	}
	return map[string]string{"state": "ready"}, nil
}

func (m *nodeModels) rpcModelSyncStop(_ context.Context, params json.RawMessage) (any, error) {
	var p proto.ModelSyncStopParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	m.syncMu.Lock()
	var active *activeModelSync
	if p.Key != "" {
		active = m.modelSyncs[p.Key]
	} else {
		for _, candidate := range m.modelSyncs {
			if candidate.transferID == p.TransferID {
				active = candidate
				break
			}
		}
	}
	m.syncMu.Unlock()
	if active == nil {
		return map[string]string{"status": "not_running"}, nil
	}
	if p.TransferID != "" && active.transferID != p.TransferID {
		return nil, errors.New("model sync transfer id mismatch")
	}
	// Mark intent before closing the connection that wakes waitModelSync.
	// Status sends already in flight may finish; cancellation must not wait for them.
	active.canceled.Store(true)
	active.receiver.Stop()
	return map[string]string{"status": "stopping"}, nil
}

// modelArchiveHardLimit bounds one peer model transfer. It is far above image
// archives' limit because a quantized trillion-parameter checkpoint alone is
// about 1.5 TB.
const modelArchiveHardLimit int64 = 4 << 40

// modelArchiveLimit is the most a transfer may carry: the expected file bytes
// plus 5% and 1 GiB for the archive's own framing, never above the hard limit.
func modelArchiveLimit(expectedFileBytes int64) int64 {
	if expectedFileBytes <= 0 || expectedFileBytes > modelArchiveHardLimit {
		return modelArchiveHardLimit
	}
	return min(expectedFileBytes+expectedFileBytes/20+1<<30, modelArchiveHardLimit)
}

// modelArchiveFits reports whether a model of the expected size fits its
// limit with that headroom. An unknown size (0) is bounded only by the hard
// limit while it streams.
func modelArchiveFits(expectedFileBytes int64) bool {
	return expectedFileBytes <= 0 || (expectedFileBytes <= modelArchiveHardLimit && expectedFileBytes+expectedFileBytes/20+1<<30 <= modelArchiveHardLimit)
}

func boundedModelSyncMessage(err error) string {
	if err == nil {
		return ""
	}
	message := err.Error()
	if len(message) > 480 {
		message = message[:480]
		for !utf8.ValidString(message) {
			message = message[:len(message)-1]
		}
	}
	return message
}
