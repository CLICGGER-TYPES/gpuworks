package terminal

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// streamWriter serializes frame writes. The output pump, the initial info frame
// and the final exit frame all write to the same stream from different
// goroutines, and interleaved frames would corrupt the protocol.
type streamWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (sw *streamWriter) frame(typ byte, payload []byte) error {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return proto.WriteTermFrame(sw.w, typ, payload)
}

func (sw *streamWriter) data(p []byte) error {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return proto.WriteTermData(sw.w, p)
}

// Serve opens a session per spec and bridges it to rw, which carries terminal
// frames in both directions. It returns when the shell exits or the peer hangs
// up, having reaped the session's process group either way.
//
// The stream is not closed here; the caller owns it.
func Serve(rw io.ReadWriter, spec Spec) error {
	slog.Info("terminal session starting", "rows", spec.Rows, "cols", spec.Cols)
	sw := &streamWriter{w: rw}
	var sess *Session
	var cleanupErr error
	var cleanupOnce sync.Once
	cleanup := func() error {
		cleanupOnce.Do(func() {
			// Keep the attached runtime client alive while its owner snapshots and
			// reaps remote descendants. Closing it first can orphan setsid jobs
			// before their original parent proves they belong to this terminal.
			if spec.Cleanup != nil {
				cleanupErr = spec.Cleanup()
			}
			if sess != nil {
				cleanupErr = errors.Join(cleanupErr, sess.Close())
			}
		})
		return cleanupErr
	}
	// Owned-session paths report cleanup errors explicitly; this defer is a fallback.
	defer func() { _ = cleanup() }()
	sess, err := Open(spec)
	if err != nil {
		slog.Warn("terminal session open failed", "err", err)
		if spec.Cleanup != nil {
			err = errors.Join(err, cleanup())
			return errors.Join(err, sw.frame(proto.TermExit, proto.EncodeExit(-1, err.Error())))
		}
		return err
	}

	if info, err := json.Marshal(sess.Info()); err == nil {
		// Best-effort: a failed info frame is not worth refusing the session
		// over, the operator just does not see the uid banner.
		_ = sw.frame(proto.TermInfo, info)
	}

	// Output pump. Ends when the pty reports EOF, which happens once the shell
	// has exited and the last slave fd is gone.
	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		buf := make([]byte, 32*1024)
		for {
			n, readErr := sess.Read(buf)
			if n > 0 {
				if err := sw.data(buf[:n]); err != nil {
					return // peer is gone; the deferred Close tears down the pty
				}
			}
			if readErr != nil {
				return
			}
		}
	}()

	// Input pump. It must not run on this goroutine: a session usually ends
	// because the shell exited, and pumpInput would still be blocked reading a
	// stream the peer has not closed, so Serve would never report the exit.
	inDone := make(chan error, 1)
	go func() { inDone <- pumpInput(rw, sess, spec.writeInput) }()

	select {
	case <-outDone:
		// An owned runtime session can outlive the local CLI. Its close result
		// must be known before the server consumes the single terminal outcome.
		if spec.Cleanup != nil {
			if err := cleanup(); err != nil {
				return errors.Join(err, sw.frame(proto.TermExit, proto.EncodeExit(-1, err.Error())))
			}
			return sw.frame(proto.TermExit, proto.EncodeExit(sess.ExitCode(), ""))
		}
		// The pty reported EOF, so the shell is gone. Report its status; the
		// input goroutine stays blocked until the caller closes the stream,
		// which it does as soon as Serve returns.
		_ = sw.frame(proto.TermExit, proto.EncodeExit(sess.ExitCode(), ""))
	case err := <-inDone:
		var input *ptyInputError
		if errors.As(err, &input) {
			// The pty took no input while the stream to the peer stands. A
			// shell that just exited does that too: its exit, when it comes
			// at once, is the session's end.
			select {
			case <-outDone:
			case <-time.After(ptyInputFailWait):
				slog.Warn("terminal session ended: the pty took no input", "err", input.err)
				err := cleanup()
				<-outDone
				// The peer is still there: tell it the shell's side ended the
				// session, so it is not taken for a lost connection.
				frameErr := sw.frame(proto.TermExit, proto.EncodeExit(-1, proto.TermExitInputFailed))
				if spec.Cleanup != nil {
					return errors.Join(err, frameErr)
				}
				return nil
			}
			if spec.Cleanup != nil {
				if err := cleanup(); err != nil {
					return errors.Join(err, sw.frame(proto.TermExit, proto.EncodeExit(-1, err.Error())))
				}
				return sw.frame(proto.TermExit, proto.EncodeExit(sess.ExitCode(), ""))
			}
			_ = sw.frame(proto.TermExit, proto.EncodeExit(sess.ExitCode(), ""))
			break
		}
		// The peer hung up (closed browser tab) or the stream broke. Tear the
		// pty down, which unblocks the output pump. No exit frame: there is no
		// longer anyone to read it.
		err = cleanup()
		<-outDone
		if spec.Cleanup != nil && err != nil {
			return err
		}
	}
	slog.Info("terminal session ended", "exit_code", sess.ExitCode())
	return nil
}

// ptyInputFailWait is how long a session whose pty took no input waits for
// the shell's own exit before it ends the session itself.
const ptyInputFailWait = time.Second

// ptyInputError is pumpInput's error for a pty that took no input, as
// opposed to a stream from the peer that ended.
type ptyInputError struct{ err error }

func (e *ptyInputError) Error() string { return "write terminal input to the pty: " + e.err.Error() }
func (e *ptyInputError) Unwrap() error { return e.err }

// pumpInput copies peer frames into the pty until the stream ends, or the
// pty takes no more input (ptyInputError). write, when not nil, takes the
// input in place of the session's pty (Spec.writeInput).
func pumpInput(r io.Reader, sess *Session, write func(*Session, []byte) (int, error)) error {
	if write == nil {
		write = func(sess *Session, p []byte) (int, error) { return sess.Write(p) }
	}
	fr := proto.NewTermFrameReader(r)
	for {
		f, err := fr.Next()
		if err != nil {
			return err
		}
		switch f.Type {
		case proto.TermData:
			if _, err := write(sess, f.Payload); err != nil {
				return &ptyInputError{err: err}
			}
		case proto.TermResize:
			rows, cols, err := proto.DecodeResize(f.Payload)
			if err != nil {
				continue // malformed resize is not worth ending the session over
			}
			_ = sess.Resize(rows, cols)
		default:
			// Ignore unknown frame types so a newer server can add them without
			// breaking older agents.
		}
	}
}
