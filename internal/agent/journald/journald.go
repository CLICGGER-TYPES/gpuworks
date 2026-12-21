// Package journald streams systemd journal lines via journalctl.
// It is the single OS subprocess adapter behind the agent's node-log follower.
package journald

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// ErrNotFound is returned when the host has no journalctl binary.
var ErrNotFound = errors.New("journalctl")

// endDetailMax bounds what is kept of journalctl's standard error.
const endDetailMax = 400

// Args builds the journalctl command line for following warning-priority
// entries of units from a cursor or timestamp. -f alone shows the last 10
// entries before following, so every stream after the first names where the
// previous stream ended.
func Args(units []string, cursor string, since time.Time) []string {
	args := []string{"-f", "-p", "warning", "--merge", "--show-cursor"}
	switch {
	case cursor != "":
		args = append(args, "--after-cursor", cursor)
	case !since.IsZero():
		// Seconds since the epoch, not a wall-clock time: a local time
		// without a zone names two instants in the hour a clock is set back.
		args = append(args, "--since", fmt.Sprintf("@%d.%06d", since.Unix(), since.Nanosecond()/1000))
	}
	for _, u := range units {
		args = append(args, "-u", u)
	}
	return args
}

// Open starts journalctl for units from cursor/since and returns a Stream.
// If journalctl is not installed, the returned error wraps ErrNotFound.
func Open(ctx context.Context, units []string, cursor string, since time.Time) (*Stream, error) {
	bin, err := exec.LookPath("journalctl")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	cmd := exec.CommandContext(ctx, bin, Args(units, cursor, since)...)
	// The command's output is copied into the pipe and the pipe closed once
	// the command has been waited for, so a reader gets every line it wrote,
	// its last (the cursor) included.
	pr, pw := io.Pipe()
	stream := &Stream{PipeReader: pr, waited: make(chan struct{})}
	cmd.Stdout = pw
	cmd.Stderr = &stream.stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		_ = pw.CloseWithError(cmd.Wait())
		close(stream.waited)
	}()
	return stream, nil
}

// Stream is one journalctl invocation's output. Closing it waits for the
// command to exit.
type Stream struct {
	*io.PipeReader
	stderr endDetail
	waited chan struct{}
}

// Close closes the stream and waits for journalctl to exit.
func (s *Stream) Close() error {
	err := s.PipeReader.Close()
	<-s.waited
	return err
}

// EndDetail is what journalctl wrote to its standard error, for the record
// of a stream that ended; valid after Close.
func (s *Stream) EndDetail() string { return s.stderr.String() }

// endDetail keeps the first endDetailMax bytes a command wrote to its
// standard error.
type endDetail struct {
	mu  sync.Mutex
	buf []byte
}

func (d *endDetail) Write(p []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if room := endDetailMax - len(d.buf); room > 0 {
		d.buf = append(d.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func (d *endDetail) String() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return strings.TrimSpace(string(d.buf))
}
