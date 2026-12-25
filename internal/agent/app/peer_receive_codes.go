package app

import (
	"errors"
	"io"
	"sync"

	agentmodelsync "gpuworks.ai/gpuworks/internal/agent/modelsync"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
)

// The codes the target of a peer copy gives its failures (ADR 0127 decision
// 5): the server records them on the copy's row. Each failure is classified
// where it happens, by errors.Is on the error it carries.

// peerRefusal is the refusal a peer copy's listen or send answers with:
// code, with err's text as its English fallback and reason.
func peerRefusal(code string, err error) error {
	return &proto.RPCError{Code: code, Message: err.Error(), Params: map[string]any{"reason": err.Error()}}
}

// remountRefusal is the listen's or the send's answer when the storage gate
// did not let it through: the gate's own STORAGE_REMOUNTING refusal, which the server retries
// (ADR 0116 decision 5), or PEER_TRANSFER_FAILED for anything else.
func remountRefusal(err error) error {
	var refusal *proto.RPCError
	if errors.As(err, &refusal) && refusal.Code == proto.ErrorStorageRemounting {
		return refusal
	}
	return peerRefusal(proto.ErrorPeerTransferFailed, err)
}

// spaceRefusalCode is the code of a free-space check that refused a copy:
// the target has no room, or its storage did not let the check run.
func spaceRefusalCode(err error) string {
	if modelDiskFull(err) {
		return proto.ErrorPeerTargetDiskFull
	}
	return proto.ErrorPeerTargetStorageUnavailable
}

// invalidCopyError marks a received model copy that is not valid: its archive
// does not unpack, or the directory it holds does not pass its check. The
// text is err's.
type invalidCopyError struct{ err error }

func (e *invalidCopyError) Error() string { return e.err.Error() }
func (e *invalidCopyError) Unwrap() error { return e.err }

func invalidCopy(err error) error {
	if err == nil {
		return nil
	}
	return &invalidCopyError{err: err}
}

// receiveFailureCode is the code of a receiver's failure whose cause the
// stream gives: the archive stopped arriving, or exceeded the limit; "" when
// it gives none.
func receiveFailureCode(err error) string {
	switch {
	case errors.Is(err, agentmodelsync.ErrArchiveTooLarge):
		return proto.ErrorPeerArchiveTooLarge
	case errors.Is(err, agentmodelsync.ErrReceiveInterrupted):
		return proto.ErrorPeerReceiveInterrupted
	}
	return ""
}

// modelReceiveFailureCode is the code of a model copy that did not arrive
// whole and in place on the target.
func modelReceiveFailureCode(err error) string {
	if code := receiveFailureCode(err); code != "" {
		return code
	}
	var invalid *invalidCopyError
	switch {
	case modelDiskFull(err):
		return proto.ErrorPeerTargetDiskFull
	case errors.As(err, &invalid):
		return proto.ErrorPeerCopyInvalid
	}
	return proto.ErrorPeerTransferFailed
}

// imageReceiveFailureCode is the code of an image copy whose receiver ended
// before the archive was handed to the runtime: the stream gives why.
func imageReceiveFailureCode(err error) string {
	if code := receiveFailureCode(err); code != "" {
		return code
	}
	return proto.ErrorPeerTransferFailed
}

// imageLoadFailureCode is the code of an image archive load that failed:
// the stream's failure (read) when reading the archive failed, the runtime
// running out of space, or the load itself failing.
func imageLoadFailureCode(err, read error) string {
	switch {
	case errors.Is(read, agentmodelsync.ErrArchiveTooLarge):
		return proto.ErrorPeerArchiveTooLarge
	case read != nil:
		return proto.ErrorPeerReceiveInterrupted
	case errors.Is(err, runtime.ErrNoSpace) || runtime.DiskFull(err):
		return proto.ErrorPeerTargetDiskFull
	}
	return proto.ErrorArchiveLoad
}

// archiveReader is the archive a load reads, recording why reading it failed
// other than at its end. A runtime may read it on a goroutine of its own.
type archiveReader struct {
	r   io.Reader
	mu  sync.Mutex
	err error
}

func (a *archiveReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if err != nil && err != io.EOF {
		a.mu.Lock()
		if a.err == nil {
			a.err = err
		}
		a.mu.Unlock()
	}
	return n, err
}

// failed is why reading the archive failed; nil when it did not.
func (a *archiveReader) failed() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.err
}
