package hub

import (
	"context"
	"encoding/json"
	"io"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// ctrlWriteTimeout bounds a peer that stops consuming its yamux stream. The
// connection's own write timeout does not cover an exhausted stream window.
const ctrlWriteTimeout = 30 * time.Second

// send writes one post-handshake envelope as a JSON line on the ctrl stream.
// It waits until the handshake replies (Registered and server Hello) have been
// written so concurrent RPCs or state pushes cannot interleave ahead of them
// while register persists node state.
func (s *Session) send(t string, id uint64, d any) error {
	if err := s.waitHandshake(context.Background()); err != nil {
		return err
	}
	return s.sendHandshake(t, id, d)
}

// sendHandshake writes one envelope as a JSON line on the ctrl stream without
// waiting for handshakeDone. Only the handshake itself calls this directly.
func (s *Session) sendHandshake(t string, id uint64, d any) error {
	if s.sendFn != nil { // test seam: observe envelopes without a transport
		return s.sendFn(t, id, d)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	env := proto.Envelope{T: t, ID: id, D: raw}
	line, err := json.Marshal(env)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	return s.writeCtrl(line)
}

// waitHandshake waits until Registered and server Hello have been written,
// the session ends, or ctx is cancelled. Sessions built directly in tests
// without handshake leave handshakeDone nil and proceed immediately.
func (s *Session) waitHandshake(ctx context.Context) error {
	if s.handshakeDone == nil {
		return nil
	}
	select {
	case <-s.handshakeDone:
		return nil
	case <-s.closed:
		return sessionClosed(s.NodeUUID)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Session) writeCtrl(line []byte) error {
	s.writeMu.Lock()
	// Start the budget after earlier writers finish, not while waiting for
	// the store or the full-replay concurrency limit.
	deadline, hasDeadline := s.ctrl.(interface{ SetWriteDeadline(time.Time) error })
	var err error
	if hasDeadline {
		err = deadline.SetWriteDeadline(s.hub.now().Add(ctrlWriteTimeout))
	}
	if err == nil {
		var n int
		n, err = s.ctrl.Write(line)
		if err == nil && n != len(line) {
			err = io.ErrShortWrite
		}
	}
	if hasDeadline {
		clearErr := deadline.SetWriteDeadline(time.Time{})
		if err == nil {
			err = clearErr
		}
	}
	s.writeMu.Unlock()
	if err != nil {
		// Partial JSON lines cannot be resumed. End this captured session,
		// never a replacement connection with the same node UUID.
		s.End(ctrlWriteEnd(err))
	}
	return err
}
