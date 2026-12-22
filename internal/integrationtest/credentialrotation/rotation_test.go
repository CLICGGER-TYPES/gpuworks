package credentialrotation

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// rotation is what w.rotate changed, for the rows to check against.
type rotation struct {
	// at and done bound the rotation: the first credential changes after
	// at, the last before done.
	at, done time.Time
	// revoked is when the node token's regeneration answered: the server
	// ended the node's session before answering.
	revoked        time.Time
	oldNodeToken   string
	newNodeToken   string
	oldFingerprint string
	newFingerprint string
	newPublicKey   string
}

// rotate rotates the three credentials an operator can rotate on a single
// server, one after the other, as the console does: the rotated node's
// token, one API key, the platform SSH key. Each is checked to have taken
// effect for what it guards before the rows look at everything else.
//
// The fourth credential of the matrix's column, a member certificate, only
// exists on a joined cluster member: its renewal is column E17c, proven by
// the dqlite-tagged renewal tests of the app package.
func (w *world) rotate(t *testing.T) rotation {
	t.Helper()
	r := rotation{at: time.Now()}
	rotated := w.node(rotatedNode)
	r.oldNodeToken = rotated.Token

	var regenerated struct {
		Token string `json:"token"`
	}
	decode(t, w.call(t, w.admin, http.MethodPost, "/api/v1/nodes/"+rotated.UUID+"/token/regenerate", nil, http.StatusOK), &regenerated)
	if regenerated.Token == "" || regenerated.Token == r.oldNodeToken {
		t.Fatalf("regenerated token %q, old %q", regenerated.Token, r.oldNodeToken)
	}
	r.newNodeToken = regenerated.Token
	r.revoked = time.Now()
	// The node's session ends at once (revoked), and its agent, still
	// holding the old token, is not let back in.
	if !w.env.EventuallyNoFail(10*time.Second, func() bool { return !w.env.Hub().Online(rotated.UUID) }) {
		t.Fatal("the rotated node's session outlived its token")
	}
	// It tries again with the old token and is refused for it.
	oldPrefix := r.oldNodeToken[:8]
	if !w.env.EventuallyNoFail(30*time.Second, func() bool {
		for _, e := range w.env.Hub().RecentRejects() {
			if e.TokenPrefix == oldPrefix && e.Reason == proto.RejectBadToken && e.At.After(r.at) {
				return true
			}
		}
		return false
	}) {
		t.Fatalf("the rotated node's agent was not refused for its old token: %+v", w.env.Hub().RecentRejects())
	}
	if w.env.Hub().Online(rotated.UUID) {
		t.Fatal("the rotated node's agent came back with the token that was regenerated")
	}
	// The operator puts the new token on the node and restarts its agent.
	w.env.StopNode(t, rotatedNode)
	rotated.Token = r.newNodeToken
	w.env.StartNode(t, rotatedNode)
	w.env.WaitNodeOnline(t, rotatedNode)

	decode(t, w.call(t, w.admin, http.MethodDelete, "/api/v1/apikeys/"+auth.PrefixOf(w.revokedKey), nil, http.StatusOK), &struct{}{})
	if status, body := w.gateway(t, w.revokedKey, http.MethodGet, "/v1/models", nil); status != http.StatusUnauthorized {
		t.Fatalf("revoked key on /v1/models = %d %s", status, body)
	}

	before, _, err := w.env.Store().PlatformSSHKey()
	if err != nil {
		t.Fatal(err)
	}
	r.oldFingerprint = before.Fingerprint
	var rotatedKey struct {
		Fingerprint string `json:"fingerprint"`
		PublicKey   string `json:"public_key"`
	}
	decode(t, w.call(t, w.admin, http.MethodPost, "/api/v1/ssh-key/rotate", nil, http.StatusOK), &rotatedKey)
	if rotatedKey.Fingerprint == "" || rotatedKey.Fingerprint == r.oldFingerprint || rotatedKey.PublicKey == "" {
		t.Fatalf("rotated platform key %+v, old fingerprint %s", rotatedKey, r.oldFingerprint)
	}
	r.newFingerprint, r.newPublicKey = rotatedKey.Fingerprint, rotatedKey.PublicKey
	r.done = time.Now()
	t.Logf("the credentials rotated from %s to %s", r.at.Format("15:04:05.000"), r.done.Format("15:04:05.000"))
	return r
}

// watch keeps asking what any client of the platform asks while the
// credentials rotate, and records every answer that was not a success.
type watch struct {
	w        *world
	stop     chan struct{}
	stopOnce sync.Once
	// rotated is closed once the rotation is over; until then the probes ask
	// without a pause.
	rotated chan struct{}
	done    sync.WaitGroup
	mu      sync.Mutex
	// asked holds when each request of each probe was sent and answered,
	// in order.
	asked  map[string][]asked
	failed []string
	// streams are the streamed answers opened before the rotation; each must
	// end with [DONE], after the rotation is over.
	streams []chan streamEnd
}

// asked is one request of a probe: when it was sent and when answered.
type asked struct{ sent, answered time.Time }

// maxProbeGap is the longest a probe may go without a request in flight
// while it watches.
const maxProbeGap = time.Second

// probePause is the time a probe waits between two requests once the rotation
// is over. A rotation can be shorter than this and fall between two requests,
// so there is no pause before.
const probePause = 50 * time.Millisecond

// streamEnd is how and when a streamed answer ended.
type streamEnd struct {
	err error
	at  time.Time
}

func (w *world) startWatch(t *testing.T) *watch {
	t.Helper()
	wt := &watch{w: w, stop: make(chan struct{}), rotated: make(chan struct{}), asked: map[string][]asked{}}
	probes := map[string]func() (int, string){
		"readyz": func() (int, string) {
			status, body := probe(w.as(""), http.MethodGet, "/api/v1/readyz", nil)
			return status, body
		},
		"v1 models with the kept key": func() (int, string) {
			status, body := probe(w.as(w.keptKey), http.MethodGet, "/v1/models", nil)
			return status, body
		},
		"chat on the steady node": func() (int, string) {
			status, body := probe(w.as(w.keptKey), http.MethodPost, "/v1/chat/completions", map[string]any{"model": "steady", "messages": []map[string]string{{"role": "user", "content": "hi"}}})
			return status, body
		},
		"dashboard summary": func() (int, string) {
			status, body := probe(w.admin, http.MethodGet, "/api/v1/dashboard/summary", nil)
			return status, body
		},
		"console session": func() (int, string) {
			status, body := probe(w.admin, http.MethodGet, "/api/v1/auth/me", nil)
			return status, body
		},
	}
	// A test that ends early stops the probes too, before the server goes.
	t.Cleanup(wt.end)
	for name, ask := range probes {
		wt.done.Add(1)
		go func() {
			defer wt.done.Done()
			for {
				var pause time.Duration
				select {
				case <-wt.rotated:
					pause = probePause
				default:
				}
				select {
				case <-wt.stop:
					return
				case <-time.After(pause):
				}
				sent := time.Now()
				status, body := ask()
				wt.mu.Lock()
				wt.asked[name] = append(wt.asked[name], asked{sent, time.Now()})
				if status != http.StatusOK {
					wt.failed = append(wt.failed, fmt.Sprintf("%s at %s: %d %.200s", name, time.Now().Format("15:04:05.000"), status, body))
				}
				wt.mu.Unlock()
			}
		}()
	}
	// Two streamed answers from the steady node, each about sixteen seconds
	// long, are in flight while the credentials rotate.
	for range 2 {
		wt.streams = append(wt.streams, w.openStream(t, "steady"))
	}
	// Every probe has been answered once before the rotation starts.
	w.env.Eventually(t, 30*time.Second, func() bool {
		wt.mu.Lock()
		defer wt.mu.Unlock()
		for name := range probes {
			if len(wt.asked[name]) == 0 {
				return false
			}
		}
		return true
	})
	return wt
}

// openStream starts a streamed chat with the kept key and reports on the
// returned channel how it ended: nil when it ended with [DONE].
func (w *world) openStream(t *testing.T, served string) chan streamEnd {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"model": served, "stream": true, "messages": []map[string]string{{"role": "user", "content": "hi"}}})
	req, _ := http.NewRequest(http.MethodPost, w.env.URL()+"/v1/chat/completions", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+w.keptKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 2 * time.Minute}).Do(req)
	if err != nil {
		t.Fatalf("stream %s: %v", served, err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("stream %s = %d", served, resp.StatusCode)
	}
	// The first delta has arrived before the rotation starts.
	reader := bufio.NewReader(resp.Body)
	first, err := reader.ReadString('\n')
	if err != nil || !strings.HasPrefix(first, "data: ") {
		resp.Body.Close()
		t.Fatalf("stream %s: first line %q %v", served, first, err)
	}
	result := make(chan streamEnd, 1)
	go func() {
		defer resp.Body.Close()
		deltas := 1
		for {
			line, err := reader.ReadString('\n')
			if strings.HasPrefix(line, "data: [DONE]") {
				if deltas < streamChunks {
					result <- streamEnd{fmt.Errorf("stream ended after %d deltas, want %d", deltas, streamChunks), time.Now()}
					return
				}
				result <- streamEnd{nil, time.Now()}
				return
			}
			if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"content"`) {
				deltas++
			}
			if err != nil {
				result <- streamEnd{fmt.Errorf("stream broke after %d deltas: %v", deltas, err), time.Now()}
				return
			}
		}
	}()
	return result
}

// end stops the probes and waits for their last answers.
func (wt *watch) end() {
	wt.stopOnce.Do(func() { close(wt.stop) })
	wt.done.Wait()
}

// finish stops the probes and holds that every probe ran while the
// credentials rotated, none failed, and every stream opened before the
// rotation ended whole once it was over.
func (wt *watch) finish(t *testing.T, r rotation) {
	t.Helper()
	for i, stream := range wt.streams {
		select {
		case end := <-stream:
			if end.err != nil {
				t.Errorf("streamed answer %d across the rotation: %v", i, end.err)
			} else if !end.at.After(r.done) {
				t.Errorf("streamed answer %d ended at %s, before the rotation was over at %s", i, end.at.Format("15:04:05.000"), r.done.Format("15:04:05.000"))
			}
		case <-time.After(time.Minute):
			t.Errorf("streamed answer %d across the rotation did not end", i)
		}
	}
	wt.end()
	wt.mu.Lock()
	defer wt.mu.Unlock()
	// Each probe was answered before the rotation started and asked again
	// after it was over, had a request in flight while it ran, and never
	// went longer than maxProbeGap without one: so no failure while it ran
	// could have gone unseen, however short the rotation was.
	window := r.at.Format("15:04:05.000") + " to " + r.done.Format("15:04:05.000")
	for name, all := range wt.asked {
		if len(all) == 0 || !all[0].answered.Before(r.at) || !all[len(all)-1].sent.After(r.done) {
			t.Errorf("probe %q did not bracket the rotation (%s): %d requests", name, window, len(all))
			continue
		}
		overlapped := false
		for i, a := range all {
			if !a.sent.After(r.done) && !a.answered.Before(r.at) {
				overlapped = true
			}
			if i > 0 && a.sent.Sub(all[i-1].answered) > maxProbeGap {
				t.Errorf("probe %q had no request in flight from %s to %s", name, all[i-1].answered.Format("15:04:05.000"), a.sent.Format("15:04:05.000"))
			}
		}
		if !overlapped {
			t.Errorf("probe %q had no request in flight while the credentials rotated (%s)", name, window)
		}
	}
	for _, failure := range wt.failed {
		t.Errorf("failed across the rotation: %s", failure)
	}
}

// probe sends one request from a watching goroutine, which must not stop the
// test: a transport error is status 0 with the error as the body.
func probe(client *testenv.APIClient, method, path string, body any) (int, string) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, err.Error()
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, client.BaseURL+path, reader)
	if err != nil {
		return 0, err.Error()
	}
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, err.Error()
	}
	return resp.StatusCode, string(raw)
}
