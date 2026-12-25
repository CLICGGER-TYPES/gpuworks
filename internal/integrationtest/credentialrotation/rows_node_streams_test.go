package credentialrotation

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	agentterminal "gpuworks.ai/gpuworks/internal/agent/terminal"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// nodeStreamCut bounds how long after the token's regeneration answered a
// stream of the rotated node is still open. The server ends the node's
// session (revoked) before it answers, which closes the node's control
// connection and lanes (ADR 0110 decisions 2 and 7); the slack is the
// client's own read of the end.
const nodeStreamCut = 3 * time.Second

// streamEnded is when and how a stream of the rotated node ended.
type streamEnded struct {
	at  time.Time
	err error
}

// heldOpen holds that a stream opened before the rotation ended at the
// node's revocation: not before it (nothing else ended it), and not later
// than nodeStreamCut after it answered.
func heldOpen(t *testing.T, what string, ended <-chan streamEnded, r rotation) {
	t.Helper()
	select {
	case e := <-ended:
		if e.at.Before(r.at) {
			t.Fatalf("the %s ended at %s, before the node's token was regenerated at %s: %v", what, e.at.Format("15:04:05.000"), r.at.Format("15:04:05.000"), e.err)
		}
		if late := e.at.Sub(r.revoked); late > nodeStreamCut {
			t.Fatalf("the %s ended %s after the regeneration answered, want <= %s: %v", what, late, nodeStreamCut, e.err)
		}
		t.Logf("the %s ended %s after the regeneration answered: %v", what, e.at.Sub(r.revoked).Round(time.Millisecond), e.err)
	default:
		t.Fatalf("the %s is still open after the node's token was regenerated", what)
	}
}

// calledFrom reports whether function (a package-qualified name, as the
// runtime spells it) is on the calling goroutine's stack. The fake driver
// and prober are shared by every caller on the node; this picks out the one
// business a row holds open, leaving the others (the log shipper, the
// engines' own probes) to the defaults.
func calledFrom(function string) bool {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, function) {
			return true
		}
		if !more {
			return false
		}
	}
}

// D1: a web terminal open on the rotated node is closed when its token is
// regenerated, and one opened afterwards reaches the node through the
// session it made with its new token.
func (w *world) rowTerminal() row {
	open := func(t *testing.T) *websocket.Conn {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		url := "ws" + strings.TrimPrefix(w.env.URL(), "http") + "/api/v1/nodes/" + w.node(rotatedNode).UUID + "/terminal?rows=24&cols=80"
		conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + w.admin.Token}}})
		if err != nil {
			t.Fatalf("open a terminal on the rotated node: %v", err)
		}
		typ, data, err := conn.Read(ctx)
		if err != nil || typ != websocket.MessageText || !strings.Contains(string(data), `"type":"info"`) {
			conn.CloseNow()
			t.Fatalf("the terminal on the rotated node did not start: %q %v", data, err)
		}
		return conn
	}
	var ended chan streamEnded
	return row{cell: "D1",
		before: func(t *testing.T) {
			if !agentterminal.Supported() {
				t.Skip("the agent has no web terminal on this platform")
			}
			conn := open(t)
			ended = make(chan streamEnded, 1)
			go func() {
				for {
					if _, _, err := conn.Read(context.Background()); err != nil {
						ended <- streamEnded{time.Now(), err}
						conn.CloseNow()
						return
					}
				}
			}()
		},
		after: func(t *testing.T, r rotation) {
			if ended == nil {
				t.Skip("the agent has no web terminal on this platform")
			}
			heldOpen(t, "terminal", ended, r)
			conn := open(t)
			_ = conn.Close(websocket.StatusNormalClosure, "done")
		},
	}
}

// D2: an instance's live log stream on the rotated node ends when the
// node's token is regenerated, and one opened afterwards follows the
// instance through the node's new session.
func (w *world) rowLogtail() row {
	const line = "INFO followed through the live log stream"
	var (
		mu    sync.Mutex
		pipes []*io.PipeWriter
	)
	// The console's live stream asks the runtime to follow the container's
	// log: here that follow stays open with one line in it until the stream
	// is closed, as a running engine's does.
	follow := func(_ string, following bool, _ int) (io.ReadCloser, error, bool) {
		if !following || !calledFrom("/internal/agent/app.(*NodeRuntime).StreamLogs") {
			return nil, nil, false
		}
		reader, writer := io.Pipe()
		mu.Lock()
		pipes = append(pipes, writer)
		mu.Unlock()
		go func() { _, _ = io.WriteString(writer, line+"\n") }()
		return reader, nil, true
	}
	instance := func(t *testing.T) string {
		serving, err := w.env.Store().DeploymentsByServedName(store.DefaultTenantID, "c1-rotated")
		if err != nil || len(serving) == 0 {
			t.Fatalf("no active deployment serves c1-rotated: %v", err)
		}
		return w.running(t, serving[0].ID, 1)[0].UUID
	}
	open := func(t *testing.T) (*http.Response, *bufio.Reader) {
		req, err := http.NewRequest(http.MethodGet, w.env.URL()+"/api/v1/instances/"+instance(t)+"/logs", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+w.admin.Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("open the live log stream: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			t.Fatalf("live log stream = %d %s", resp.StatusCode, body)
		}
		reader := bufio.NewReader(resp.Body)
		for _, want := range []string{"event: ping\n", "data: {}\n", "\n"} {
			got, err := reader.ReadString('\n')
			if err != nil || got != want {
				resp.Body.Close()
				t.Fatalf("live log stream's initial ping line = %q %v, want %q", got, err, want)
			}
		}
		got, err := reader.ReadString('\n')
		if err != nil || got != "data: "+line+"\n" {
			resp.Body.Close()
			t.Fatalf("live log stream's first line = %q %v", got, err)
		}
		return resp, reader
	}
	var ended chan streamEnded
	return row{cell: "D2",
		before: func(t *testing.T) {
			w.node(rotatedNode).Driver.OnLogs(follow)
			w.t.Cleanup(func() {
				mu.Lock()
				defer mu.Unlock()
				for _, p := range pipes {
					_ = p.Close()
				}
			})
			resp, reader := open(t)
			ended = make(chan streamEnded, 1)
			go func() {
				defer resp.Body.Close()
				for {
					if _, err := reader.ReadString('\n'); err != nil {
						ended <- streamEnded{time.Now(), err}
						return
					}
				}
			}()
		},
		after: func(t *testing.T, r rotation) {
			heldOpen(t, "live log stream", ended, r)
			resp, _ := open(t)
			resp.Body.Close()
		},
	}
}

// sseEvent is one event the console's event stream sent.
type sseEvent struct {
	at          time.Time
	name        string
	key, reason string
}

// D5: the console's event stream is the console's, not the node's: one
// open across the regeneration stays open, keeps its keepalive, and carries
// the rotated node's changes in order (its token, its session ending, its
// return); the rejects list shows the old token refused.
func (w *world) rowEventStream() row {
	var (
		mu     sync.Mutex
		events []sseEvent
		ended  = make(chan streamEnded, 1)
		cancel context.CancelFunc
	)
	return row{cell: "D5",
		before: func(t *testing.T) {
			var ctx context.Context
			ctx, cancel = context.WithCancel(context.Background())
			w.t.Cleanup(cancel)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.env.URL()+"/api/v1/events", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+w.admin.Token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("open the event stream: %v", err)
			}
			if resp.StatusCode != http.StatusOK {
				resp.Body.Close()
				t.Fatalf("event stream = %d", resp.StatusCode)
			}
			first := make(chan struct{})
			go func() {
				defer resp.Body.Close()
				reader := bufio.NewReader(resp.Body)
				var name string
				signalled := false
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						ended <- streamEnded{time.Now(), err}
						return
					}
					line = strings.TrimRight(line, "\n")
					switch {
					case strings.HasPrefix(line, "event: "):
						name = strings.TrimPrefix(line, "event: ")
					case strings.HasPrefix(line, "data: "):
						var data struct{ Key, Reason string }
						_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &data)
						mu.Lock()
						events = append(events, sseEvent{time.Now(), name, data.Key, data.Reason})
						mu.Unlock()
						if !signalled {
							signalled = true
							close(first)
						}
					}
				}
			}()
			select {
			case <-first:
			case <-time.After(10 * time.Second):
				t.Fatal("the event stream sent nothing")
			}
		},
		after: func(t *testing.T, r rotation) {
			select {
			case e := <-ended:
				t.Fatalf("the event stream ended at %s (regeneration at %s): %v", e.at.Format("15:04:05.000"), r.revoked.Format("15:04:05.000"), e.err)
			default:
			}
			mu.Lock()
			seen := append([]sseEvent(nil), events...)
			mu.Unlock()
			// Its keepalive went on through the rotation.
			last := time.Time{}
			for _, e := range seen {
				if e.name != "ping" || e.at.Before(r.at.Add(-5*time.Second)) {
					continue
				}
				if !last.IsZero() && e.at.Sub(last) > 6*time.Second {
					t.Fatalf("the event stream was silent from %s to %s across the rotation", last.Format("15:04:05.000"), e.at.Format("15:04:05.000"))
				}
				last = e.at
			}
			if last.Before(r.done) {
				t.Fatalf("the event stream's last ping was at %s, before the rotation finished at %s", last.Format("15:04:05.000"), r.done.Format("15:04:05.000"))
			}
			// The rotated node's changes, in order.
			want := []string{"token", "state:offline", "state:online"}
			var got []string
			for _, e := range seen {
				if e.name == "node" && e.key == w.node(rotatedNode).UUID && !e.at.Before(r.at) {
					got = append(got, e.reason)
				}
			}
			next := 0
			for _, reason := range got {
				if next < len(want) && reason == want[next] {
					next++
				}
			}
			if next != len(want) {
				t.Fatalf("the event stream carried the rotated node's changes %v, want %v in that order", got, want)
			}
			// The console's rejects list shows the old token refused.
			var rejects struct {
				Items []struct {
					TokenPrefix string `json:"token_prefix"`
					Reason      string `json:"reason"`
				} `json:"items"`
			}
			decode(t, w.call(t, w.admin, http.MethodGet, "/api/v1/agent/rejects", nil, http.StatusOK), &rejects)
			for _, rej := range rejects.Items {
				if rej.TokenPrefix == r.oldNodeToken[:8] && rej.Reason == proto.RejectBadToken {
					return
				}
			}
			t.Fatalf("the rejects list does not show the old token %s… refused: %s", r.oldNodeToken[:8], fmt.Sprint(rejects.Items))
		},
	}
}
