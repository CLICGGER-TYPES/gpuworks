package app

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/modelscan"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/proto"
)

// The codes the source of a peer copy gives a send that failed (ADR 0127
// decision 5): every error its send returns is a refusal with a code, which
// the server records on the copy's row. A failure of the source's own copy is
// classified where it happens: the archive is produced into an archiveWriter,
// and a failure that the writer did not cause, on a send that was not
// stopped, is the source's.

// sourceCopyError marks a send that failed because the source could not
// produce the archive from its own copy. The text is err's.
type sourceCopyError struct {
	err  error
	code string
}

func (e *sourceCopyError) Error() string { return e.err.Error() }
func (e *sourceCopyError) Unwrap() error { return e.err }

// archiveWriter is where a send's archive is written, recording the first
// write that failed: the connection to the target broke, the target stopped
// reading, or the send was stopped while a rate limit held it.
type archiveWriter struct {
	w   io.Writer
	mu  sync.Mutex
	err error
}

func (a *archiveWriter) Write(p []byte) (int, error) {
	n, err := a.w.Write(p)
	if err != nil {
		a.mu.Lock()
		if a.err == nil {
			a.err = err
		}
		a.mu.Unlock()
	}
	return n, err
}

// failed is why writing the archive out failed; nil when it did not.
func (a *archiveWriter) failed() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.err
}

// sourceCopyFailed reports whether err, from producing an archive into out,
// is the source's own: the send was not stopped and every write went through,
// so what failed is reading the copy.
func sourceCopyFailed(ctx context.Context, err error, out *archiveWriter) bool {
	return err != nil && ctx.Err() == nil && out.failed() == nil
}

// peerSendFailureCode is the code of a send that did not finish: the
// source's own when its copy failed it, PEER_TRANSFER_FAILED otherwise (the
// target or the network ended it, and the target reports why).
func peerSendFailureCode(err error) string {
	var source *sourceCopyError
	if errors.As(err, &source) {
		return source.code
	}
	return proto.ErrorPeerTransferFailed
}

// sourceCopyCheckCode is the code of a model copy that did not pass its check
// when the source was asked to send it: the directory is not there, or was
// read and is not a finished model (PEER_SOURCE_UNAVAILABLE: this node holds
// no complete copy); anything else is the directory failing to read (an I/O
// error, a stale mount, permissions), which is PEER_SOURCE_READ_FAILED.
func sourceCopyCheckCode(err error) string {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, modelscan.ErrNotAFinishedModelDir) {
		return proto.ErrorPeerSourceUnavailable
	}
	return proto.ErrorPeerSourceReadFailed
}

// imageSaveFailureCode is the code of an image save that failed on the
// source: the runtime no longer holds the image, or the save itself failed.
// The runtime is asked once, after the failure.
func imageSaveFailureCode(ctx context.Context, driver runtime.Driver, image string) string {
	inspector, ok := driver.(runtime.ImageInspector)
	if !ok {
		return proto.ErrorPeerSourceReadFailed
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := inspector.InspectImage(ctx, image); errors.Is(err, runtime.ErrImageNotFound) {
		return proto.ErrorPeerSourceUnavailable
	}
	return proto.ErrorPeerSourceReadFailed
}
