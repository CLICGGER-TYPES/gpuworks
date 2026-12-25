//go:build linux || darwin

package terminal

import (
	"errors"
	"io"
	"syscall"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// serveExit runs Serve over pipes, sends it the given input frames one by
// one, and returns the exit frame Serve ends the session with (ok false when
// the stream ended without one) once Serve has returned.
func serveExit(t *testing.T, write func(*Session, []byte) (int, error), inputs ...string) (code int32, reason string, ok bool) {
	t.Helper()
	peerReader, agentWriter := io.Pipe() // agent -> peer
	agentReader, peerWriter := io.Pipe() // peer -> agent
	defer peerWriter.Close()

	served := make(chan error, 1)
	go func() {
		served <- Serve(pipeRW{Reader: agentReader, Writer: agentWriter}, Spec{Rows: 24, Cols: 80, Grace: 300 * time.Millisecond, writeInput: write})
		_ = agentWriter.Close()
	}()
	type exit struct {
		code   int32
		reason string
		ok     bool
	}
	exited := make(chan exit, 1)
	go func() {
		var got exit
		fr := proto.NewTermFrameReader(peerReader)
		for {
			f, err := fr.Next()
			if err != nil {
				exited <- got
				return
			}
			if f.Type == proto.TermExit {
				if c, r, err := proto.DecodeExit(f.Payload); err == nil {
					got = exit{c, r, true}
				}
			}
		}
	}()
	for _, in := range inputs {
		if err := proto.WriteTermFrame(peerWriter, proto.TermData, []byte(in)); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("Serve returned %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Serve did not return while the peer was still connected")
	}
	got := <-exited
	return got.code, got.reason, got.ok
}

// A pty that takes no input while the shell runs and the peer is connected
// ends the session with an exit frame that says so: the server must not take
// the end for a cut connection (it does for a stream without an exit frame).
func TestServeEndsWithAnExitFrameWhenThePtyTakesNoInput(t *testing.T) {
	refuse := func(*Session, []byte) (int, error) { return 0, syscall.EIO }
	code, reason, ok := serveExit(t, refuse, "echo hello\n")
	if !ok {
		t.Fatal("the session ended without an exit frame, as a cut connection does")
	}
	if code != -1 || reason != proto.TermExitInputFailed {
		t.Fatalf("exit = code %d reason %q, want -1 %q", code, reason, proto.TermExitInputFailed)
	}
}

// A pty refuses input once its shell has exited, too. That end is the
// shell's: the exit frame carries the shell's status and no reason.
func TestServeReportsTheShellsExitWhenInputFailsBecauseItExited(t *testing.T) {
	writes := 0
	write := func(sess *Session, p []byte) (int, error) {
		if writes++; writes == 1 {
			return sess.Write(p)
		}
		<-sess.waited // the shell has exited: a write to its pty now fails
		return 0, syscall.EIO
	}

	code, reason, ok := serveExit(t, write, "exit 7\n", "x")
	if !ok || code != 7 || reason != "" {
		t.Fatalf("exit = code %d reason %q (frame %v), want the shell's 7 and no reason", code, reason, ok)
	}
}

// pumpInput tells a pty that took no input from a stream that ended.
func TestPumpInputNamesAPtyWriteFailure(t *testing.T) {
	refuse := func(*Session, []byte) (int, error) { return 0, syscall.EIO }
	pr, pw := io.Pipe()
	go func() {
		_ = proto.WriteTermFrame(pw, proto.TermData, []byte("x"))
		_ = pw.Close()
	}()
	var input *ptyInputError
	if err := pumpInput(pr, &Session{}, refuse); !errors.As(err, &input) || !errors.Is(err, syscall.EIO) {
		t.Fatalf("pumpInput returned %v, want a ptyInputError over EIO", err)
	}
	pr2, pw2 := io.Pipe()
	_ = pw2.Close()
	if err := pumpInput(pr2, &Session{}, refuse); errors.As(err, &input) || err != io.EOF {
		t.Fatalf("pumpInput on an ended stream returned %v, want io.EOF", err)
	}
}
