package proto

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// CapLogtailEnd: the server reads the end frame an agent writes as the last
// line of a logtail stream (LogtailEnd). An agent writes the frame, and
// escapes container lines that would look like one, only on a connection
// whose server hello advertises this; an older server reads the stream as
// plain lines, and a stream of an older agent simply ends (the server then
// knows no reason).
const CapLogtailEnd = "logtail.end"

// Why a logtail stream ended, written by the agent in its end frame. The
// server decides what the console does with each (whether to follow again).
const (
	// ErrorLogFollowContainerStopped: the instance's container is not
	// running (stopped, exited or removed), so there is nothing to follow.
	ErrorLogFollowContainerStopped = "LOG_FOLLOW_CONTAINER_STOPPED"
	// ErrorLogFollowBroken: the runtime's log reader for the container keeps
	// ending right after it starts while the container runs ({runtime,
	// restarts}). Docker does this once its json-file log holds a record cut
	// short (a full disk while it was written); recreating the container
	// (the instance) gives it a new log.
	ErrorLogFollowBroken = "LOG_FOLLOW_BROKEN"
	// ErrorLogFollowUnavailable: the agent could not open the container's
	// log through its runtime ({runtime}).
	ErrorLogFollowUnavailable = "LOG_FOLLOW_UNAVAILABLE"
	// ErrorLogFollowNoRuntime: the node has no container runtime configured,
	// so there is no log to open.
	ErrorLogFollowNoRuntime = "LOG_FOLLOW_NO_RUNTIME"
)

// LogtailEnd is the end frame of a logtail stream: why it ended, with the
// parameters of its code. It is also the error the agent's log follower
// returns for such an end.
type LogtailEnd struct {
	Code string `json:"code"`
	// Runtime names the container runtime (docker, nerdctl, ...), for
	// ErrorLogFollowBroken and ErrorLogFollowUnavailable.
	Runtime string `json:"runtime,omitempty"`
	// Restarts is how many times in a row the log reader ended, for
	// ErrorLogFollowBroken.
	Restarts int `json:"restarts,omitempty"`
}

// TInstanceLogFollow is agent→server: how the log shipper's follow of an
// instance ended, when the instance's timeline should show it
// (InstanceLogFollow). A server that does not know the message drops it.
const TInstanceLogFollow = "status.instance_log_follow"

// InstanceLogFollow is the body of TInstanceLogFollow. The agent sends it
// once per break (ErrorLogFollowBroken), not on each retry of the same one.
type InstanceLogFollow struct {
	UUID string     `json:"uuid"`
	End  LogtailEnd `json:"end"`
}

// Error is the English fallback of the end's code.
func (e *LogtailEnd) Error() string {
	switch e.Code {
	case ErrorLogFollowContainerStopped:
		return "the instance's container is not running"
	case ErrorLogFollowBroken:
		return fmt.Sprintf("the %s log reader for the container ended %d times in a row while the container runs; its log may be damaged, recreate the instance", e.Runtime, e.Restarts)
	case ErrorLogFollowUnavailable:
		return fmt.Sprintf("the container's log could not be opened through %s", e.Runtime)
	case ErrorLogFollowNoRuntime:
		return "the node has no container runtime configured"
	}
	return "the log stream ended: " + e.Code
}

// logtailMark starts an end frame (logtailMark followed by its JSON). A
// container line that begins with the mark is written with one more mark in
// front, which the reader removes, so no container output reads as a frame.
const logtailMark = "\x1e"

// NewLogtailEscaper returns a writer for the lines of a framed logtail stream
// (one that may end with an end frame): it writes what it is given to w, with
// one more logtailMark in front of every line that begins with the mark.
func NewLogtailEscaper(w io.Writer) io.Writer { return &logtailEscaper{w: w, lineStart: true} }

type logtailEscaper struct {
	w         io.Writer
	lineStart bool
}

func (e *logtailEscaper) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		if e.lineStart && p[0] == logtailMark[0] {
			if _, err := io.WriteString(e.w, logtailMark); err != nil {
				return written, err
			}
		}
		n := len(p)
		if i := bytes.IndexByte(p, '\n'); i >= 0 {
			n = i + 1
		}
		m, err := e.w.Write(p[:n])
		written += m
		if err != nil {
			return written, err
		}
		e.lineStart = p[n-1] == '\n'
		p = p[n:]
	}
	return written, nil
}

// WriteLogtailEnd writes the end frame of a framed logtail stream. The lines
// before it must have gone through NewLogtailEscaper and end with a newline.
func WriteLogtailEnd(w io.Writer, end LogtailEnd) error {
	raw, err := json.Marshal(end)
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, logtailMark+string(raw)+"\n")
	return err
}

// ReadLogtailLine reads one line of a logtail stream (without its newline):
// the container line it carries, or the stream's end frame. A line of an
// older agent (which escapes nothing) reads as itself unless it happens to
// begin with the mark.
func ReadLogtailLine(line string) (text string, end *LogtailEnd) {
	if !strings.HasPrefix(line, logtailMark) {
		return line, nil
	}
	rest := line[len(logtailMark):]
	if strings.HasPrefix(rest, logtailMark) {
		return rest, nil
	}
	var e LogtailEnd
	if strings.HasPrefix(rest, "{") && json.Unmarshal([]byte(rest), &e) == nil && e.Code != "" {
		return "", &e
	}
	return line, nil
}
