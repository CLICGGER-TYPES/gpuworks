package app

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	yamux "github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/runtime/recording"
	"gpuworks.ai/gpuworks/internal/proto"
)

// How the fake control plane answers one ctrl connect.
const (
	answerCut      = "cut"       // the connection closes before any answer (the member is down)
	answerLater    = "later"     // a closed member: 503, Retry-After 2, refusal code
	answerLaterOld = "later-old" // an older closed member: 503 and the refusal code only
	answerUpgrade  = "upgrade"   // a cluster upgrade: 503, Retry-After 5, product error
	answerAuth     = "auth"      // 401 before the upgrade
	answerEntry503 = "entry-503" // an entry layer's own 503: no Retry-After, no refusal code
	answerRevoked  = "revoked"   // a revoked member: 503, the refusal code, no Retry-After
	answerBadToken = "bad_token" // upgraded, then the handshake rejects the token
	// answerGrowthRefused: upgraded, then the handshake refuses a node that
	// never joined while the server refuses growth, with the limit's code.
	answerGrowthRefused = "growth_refused"
	// answerDropWaitRegistered: upgraded and hello read, then closed before
	// Registered (the agent fails in wait_registered with reason=transport).
	answerDropWaitRegistered = "drop_wait_registered"
	answerHandshake          = "handshake" // upgraded and the hello read: the control plane serves
	// answerServedPrefix, followed by a duration ("served 35s"): the server
	// registers the agent, serves it for that long on the agent's clock and
	// then drops the session, as a leader change does.
	answerServedPrefix = "served "
)

// fakeClock is the agent's clock in these tests: the server's script moves
// it by the time it serves a session, and the agent's reconnect wait by the
// wait.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// controlPlaneScript answers the agent's ctrl connects in the order of its
// script, header for header as the server does (app.answerNotReady,
// businessHandlerGate.serveClosed, hub's handshake reject), and serves the
// handshake once the script is done.
type controlPlaneScript struct {
	clock  *fakeClock
	mu     sync.Mutex
	script []string
	hello  chan proto.Hello
}

func (s *controlPlaneScript) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	answer := answerHandshake
	if len(s.script) > 0 {
		answer, s.script = s.script[0], s.script[1:]
	}
	s.mu.Unlock()
	switch answer {
	case answerCut:
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = conn.Close()
		}
	case answerLater, answerLaterOld:
		w.Header().Set(proto.RefusalHeader, "no_business_generation")
		w.Header().Set("Cache-Control", "no-store")
		if answer == answerLater {
			w.Header().Set("Retry-After", "2")
		}
		http.Error(w, "member business service is not ready", http.StatusServiceUnavailable)
	case answerUpgrade:
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set(proto.RefusalHeader, "cluster_upgrade")
		w.Header().Set("Retry-After", "5")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"the control-plane cluster is being upgraded; the request was not processed","code":"CLUSTER_UPGRADE_IN_PROGRESS"}` + "\n"))
	case answerAuth:
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	case answerRevoked:
		// answerNotReady for a code that persists: no Retry-After.
		w.Header().Set(proto.RefusalHeader, proto.RefusalMemberRevoked)
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "member business service is not ready", http.StatusServiceUnavailable)
	case answerEntry503:
		// HAProxy's answer when no server is available (errorfile 503).
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("<html><body><h1>503 Service Unavailable</h1>\nNo server is available to handle this request.\n</body></html>\n"))
	default:
		s.handshake(w, r, answer)
	}
}

// handshake upgrades and reads the agent's stream header and hello. Then it
// rejects the token, serves the session for a while and drops it, or
// reports the hello and holds the session, as answer says.
func (s *controlPlaneScript) handshake(w http.ResponseWriter, r *http.Request, answer string) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	c.SetReadLimit(-1)
	nc := websocket.NetConn(context.Background(), c, websocket.MessageBinary)
	defer nc.Close()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, err := yamux.Server(nc, cfg, nil)
	if err != nil {
		return
	}
	defer sess.Close()
	stream, err := sess.AcceptStream()
	if err != nil {
		return
	}
	in := bufio.NewReader(stream)
	if _, err := in.ReadBytes('\n'); err != nil { // stream header
		return
	}
	line, err := in.ReadBytes('\n')
	if err != nil {
		return
	}
	var env proto.Envelope
	var hello proto.Hello
	if json.Unmarshal(line, &env) != nil || env.T != proto.THello || json.Unmarshal(env.D, &hello) != nil {
		return
	}
	write := func(t string, d any) {
		raw, _ := json.Marshal(d)
		out, _ := json.Marshal(proto.Envelope{T: t, D: raw})
		_, _ = stream.Write(append(out, '\n'))
	}
	if served, ok := strings.CutPrefix(answer, answerServedPrefix); ok {
		hold, err := time.ParseDuration(served)
		if err != nil {
			panic(err)
		}
		write(proto.TRegistered, proto.Registered{NodeUUID: "node-1", Proto: 1})
		write(proto.THello, proto.Hello{ProtoMin: 1, ProtoMax: 1})
		// The agent's first line after the handshake: it has registered,
		// so its served time runs from here.
		if _, err := in.ReadBytes('\n'); err != nil {
			return
		}
		s.clock.Advance(hold)
		return // the session drops
	}
	switch answer {
	case answerBadToken:
		write(proto.TReject, proto.Reject{Reason: proto.RejectBadToken})
	case answerGrowthRefused:
		write(proto.TReject, proto.Reject{Reason: proto.RejectGrowthRefused, Code: "FAKE_OVER_QUOTA", Detail: "over the capacity"})
	case answerDropWaitRegistered:
		return
	default:
		s.hello <- hello
	}
	_, _ = io.Copy(io.Discard, in) // until the agent hangs up
}

// runScripted runs the agent against the script with the reconnect wait
// recorded instead of waited out. It returns the waits seen before the
// control plane served the handshake, or before stopAfter waits.
func runScripted(t *testing.T, stopAfter int, script ...string) []time.Duration {
	t.Helper()
	clock := &fakeClock{t: time.Date(2026, 12, 3, 20, 5, 44, 0, time.UTC)}
	cp := &controlPlaneScript{clock: clock, script: script, hello: make(chan proto.Hello, 1)}
	srv := httptest.NewServer(cp)
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := newTestAgent(t, Config{
		ServerURL: srv.URL, Token: "node-token",
		Driver: recording.New(filepath.Join(t.TempDir(), "calls.jsonl")),
		Prober: &gpu.FixedProber{VendorName: "nvidia"},
	})
	a.log = slog.New(slog.DiscardHandler)
	a.now = clock.Now
	var mu sync.Mutex
	var waits []time.Duration
	a.wait = func(ctx context.Context, d time.Duration) bool {
		mu.Lock()
		waits = append(waits, d)
		n := len(waits)
		mu.Unlock()
		clock.Advance(d)
		if stopAfter > 0 && n >= stopAfter {
			cancel()
		}
		return ctx.Err() == nil
	}
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	select {
	case <-cp.hello:
		cancel()
	case <-ctx.Done():
	case err := <-done:
		t.Fatalf("Run returned before the control plane served: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the agent did not reach the control plane")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run after cancel = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	mu.Lock()
	defer mu.Unlock()
	return append([]time.Duration(nil), waits...)
}

type waitWindow struct{ min, max time.Duration }

func exactly(d time.Duration) waitWindow { return waitWindow{d, d} }

// laterWindow is the wait after a refusal with Retry-After d: d plus up to
// half of it.
func laterWindow(d time.Duration) waitWindow { return waitWindow{d, d + d/2} }

// halfWindow is a wait drawn from the upper half of d.
func halfWindow(d time.Duration) waitWindow { return waitWindow{d / 2, d} }

func checkWaits(t *testing.T, got []time.Duration, want []waitWindow) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("waits %v, want %d of them", got, len(want))
	}
	for i, w := range want {
		if got[i] < w.min || got[i] > w.max {
			t.Fatalf("wait %d = %v, want %v-%v; all: %v", i, got[i], w.min, w.max, got)
		}
	}
}

// The S09 outage: every member down, then the cluster starting and refusing
// with Retry-After until it opens. While nothing answers the agent backs off;
// once the control plane answers with a Retry-After the agent comes back
// after it, not after the 4, 8, 16 and 30 s its backoff had in store, and it
// connects on the first attempt after the control plane opens.
func TestAgentComesBackAfterRetryAfterOnceTheControlPlaneAnswers(t *testing.T) {
	waits := runScripted(t, 0, answerCut, answerCut, answerLater, answerLater, answerLater, answerLater)
	checkWaits(t, waits, []waitWindow{
		exactly(time.Second), exactly(2 * time.Second),
		laterWindow(2 * time.Second), laterWindow(2 * time.Second), laterWindow(2 * time.Second), laterWindow(2 * time.Second),
	})
}

// A refusal that says when to come back starts the backoff again: the member
// going down after it is retried after 1 s, not where the backoff had got to.
// An older server's refusal without Retry-After is retried after the 2 s a
// current server asks for, and a cluster upgrade after its own 5 s.
func TestAgentRetryAfterResetsTheBackoff(t *testing.T) {
	waits := runScripted(t, 0, answerCut, answerCut, answerCut, answerLaterOld, answerUpgrade, answerCut, answerCut)
	checkWaits(t, waits, []waitWindow{
		exactly(time.Second), exactly(2 * time.Second), exactly(4 * time.Second),
		laterWindow(2 * time.Second), laterWindow(5 * time.Second),
		exactly(time.Second), exactly(2 * time.Second),
	})
}

// An authentication refusal says nothing about when it will pass: a 401 at
// the upgrade keeps the backoff, and a token the handshake rejects keeps the
// longer wait the agent already had for it.
func TestAgentAuthRefusalsKeepTheirBackoff(t *testing.T) {
	t.Run("401", func(t *testing.T) {
		waits := runScripted(t, 0, answerAuth, answerAuth, answerAuth)
		checkWaits(t, waits, []waitWindow{exactly(time.Second), exactly(2 * time.Second), exactly(4 * time.Second)})
	})
	t.Run("bad token", func(t *testing.T) {
		waits := runScripted(t, 0, answerBadToken)
		checkWaits(t, waits, []waitWindow{exactly(5 * time.Minute)})
	})
}

// A node that never joined, refused while the server refuses growth, waits
// the minutes any handshake refusal waits, never a tight loop; once the
// server lets it join it connects on the next attempt. That the refusal asks
// for no new enrollment is TestReenrollAfterRejectGivesAFreshTokenOnlyForAnUnknownOne's
// (reenroll_test.go): this agent has no enrollment to ask.
func TestAgentWaitsAfterAGrowthRefusalAndJoinsOnceItLifts(t *testing.T) {
	waits := runScripted(t, 0, answerGrowthRefused, answerGrowthRefused, answerGrowthRefused)
	checkWaits(t, waits, []waitWindow{exactly(5 * time.Minute), exactly(5 * time.Minute), exactly(5 * time.Minute)})
}

// Cancelling the agent while it waits for a Retry-After ends Run at once.
func TestAgentCancelledWhileWaitingForRetryAfter(t *testing.T) {
	waits := runScripted(t, 1, answerLater, answerLater)
	checkWaits(t, waits, []waitWindow{laterWindow(2 * time.Second)})
}

// fastWindow is the wait after a served session dropped.
var fastWindow = waitWindow{0, fastReconnectWindow}

// The soak's leader churn (S16): one long outage climbs the sequence to its
// 30 s maximum, then the leader changes every 30-40 s, and each change ends
// a session the server had registered and served. Every such drop is
// redialled within the fast window, and the sequence starts again: the next
// failures wait about 1 and 2 s, not 30.
func TestAgentServedSessionsReconnectFastAfterAnOutage(t *testing.T) {
	waits := runScripted(t, 0,
		answerCut, answerCut, answerCut, answerCut, answerCut, answerCut, answerCut,
		answerServedPrefix+"35s", answerServedPrefix+"30s", answerServedPrefix+"40s", answerServedPrefix+"29s",
		answerCut, answerCut)
	checkWaits(t, waits, []waitWindow{
		exactly(time.Second), exactly(2 * time.Second), exactly(4 * time.Second), exactly(8 * time.Second),
		exactly(16 * time.Second), exactly(30 * time.Second), exactly(30 * time.Second),
		fastWindow, fastWindow, fastWindow, fastWindow,
		halfWindow(time.Second), halfWindow(2 * time.Second),
	})
}

// A server that registers the agent and drops it at once, or within the
// served minimum, is not redialled in a loop: those sessions climb the
// sequence as refusals do. One served for the minimum counts as served.
func TestAgentAcceptThenDropBacksOff(t *testing.T) {
	waits := runScripted(t, 0,
		answerServedPrefix+"0s", answerServedPrefix+"0s", answerServedPrefix+"9s", answerServedPrefix+"0s",
		answerServedPrefix+"10s", answerServedPrefix+"0s")
	checkWaits(t, waits, []waitWindow{
		exactly(time.Second), exactly(2 * time.Second), exactly(4 * time.Second), exactly(8 * time.Second),
		fastWindow, exactly(time.Second),
	})
}

// A full outage behind an entry that takes not-ready members out of its
// pool: once every member is down the entry resets the connection or answers
// its own bare 503, and no member's Retry-After reaches the agent. An agent
// that had a session served waits at most 5 s between attempts, instead of
// climbing to 30 s, so it is back within about 5 s of the entry putting a
// member back.
func TestAgentBehindAReadinessEntryAfterALossWaitsAtMostFiveSeconds(t *testing.T) {
	waits := runScripted(t, 0, answerServedPrefix+"10m",
		answerCut, answerEntry503, answerCut, answerEntry503, answerCut, answerEntry503, answerCut, answerCut)
	checkWaits(t, waits, []waitWindow{
		fastWindow,
		halfWindow(time.Second), halfWindow(2 * time.Second), halfWindow(4 * time.Second),
		halfWindow(5 * time.Second), halfWindow(5 * time.Second), halfWindow(5 * time.Second),
		halfWindow(5 * time.Second), halfWindow(5 * time.Second),
	})
}

// An agent that never had a session served (a new node, a wrong address)
// keeps the usual sequence behind the same entry.
func TestAgentBehindAReadinessEntryNeverServedKeepsTheSequence(t *testing.T) {
	waits := runScripted(t, 0, answerEntry503, answerCut, answerEntry503, answerCut, answerEntry503, answerCut, answerCut)
	checkWaits(t, waits, []waitWindow{
		exactly(time.Second), exactly(2 * time.Second), exactly(4 * time.Second), exactly(8 * time.Second),
		exactly(16 * time.Second), exactly(30 * time.Second), exactly(30 * time.Second),
	})
}

// Ten minutes after the last served session ended, an agent that has not got
// back in keeps the usual sequence: the cap does not hold without end.
func TestAgentRecentLossCapEnds(t *testing.T) {
	script := []string{answerServedPrefix + "10m"}
	for range 200 {
		script = append(script, answerCut)
	}
	waits := runScripted(t, 0, script...)
	var elapsed time.Duration
	for i, d := range waits[1:] {
		if elapsed < recentLossWindow-recentLossMax && d > recentLossMax {
			t.Fatalf("wait %d = %v at %v after the loss, want at most %v", i, d, elapsed, recentLossMax)
		}
		elapsed += d
	}
	if last := waits[len(waits)-1]; last != 30*time.Second {
		t.Fatalf("last wait %v at %v after the loss, want the 30s sequence back", last, elapsed)
	}
}

// Repeated refusals with one reason write one warning a minute, saying how
// many they held back; a new reason, or the end of a session the server had
// accepted, is written at once, after the count still held back for the old
// reason, under that reason.
func TestRepeatedConnectFailuresWarnOnceAMinute(t *testing.T) {
	var out strings.Builder
	log := slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}}))
	var l repeatedFailureLog
	now := policyStart
	for range 30 { // a refusal every 2.5 s for 75 s
		l.warnReason(log, now, "ws_upgrade", false)
		now = now.Add(2500 * time.Millisecond)
	}
	l.warnReason(log, now, "transport", false)
	l.warnReason(log, now.Add(time.Second), "transport", true)
	want := strings.Join([]string{
		`level=WARN msg="connection ended" reason=ws_upgrade`,
		`level=WARN msg="connection ended" reason=ws_upgrade suppressed_since_last=23`,
		`level=WARN msg="connection failures not logged" reason=ws_upgrade count=5`,
		`level=WARN msg="connection ended" reason=transport`,
		`level=WARN msg="connection ended" reason=transport`,
	}, "\n") + "\n"
	if out.String() != want {
		t.Fatalf("warnings:\n%s\nwant:\n%s", out.String(), want)
	}
}

// The cap after a loss is for a control plane that does not answer. One that
// answers and refuses keeps the full sequence, also within 10 minutes of a
// served session: an authentication refusal, and a member revoked (or in
// another state an operator has to end) while it served, which the fleet
// must not poll every few seconds.
func TestAgentAnsweredRefusalsAfterALossKeepTheFullBackoff(t *testing.T) {
	for name, answer := range map[string]string{"401": answerAuth, "member_revoked": answerRevoked} {
		t.Run(name, func(t *testing.T) {
			waits := runScripted(t, 0, answerServedPrefix+"10m", answer, answer, answer, answer, answer, answer, answer)
			checkWaits(t, waits, []waitWindow{
				fastWindow,
				exactly(time.Second), exactly(2 * time.Second), exactly(4 * time.Second), exactly(8 * time.Second),
				exactly(16 * time.Second), exactly(30 * time.Second), exactly(30 * time.Second),
			})
		})
	}
}

// Reproduces GWKS-952 / GWKS-894 / GWKS-915 reconnect logging: during a run of
// consecutive reconnect failures, repeatedFailureLog still rate-limits Warn
// records (selflog), while every Info "reconnecting" line records the failure
// reason and stage so consecutive wait_registered/ws_upgrade failures are never
// reduced to bare "reconnecting in=...".
func TestReconnectLogRecordsReasonAndStageForEveryFailedAttempt(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)}
	cp := &controlPlaneScript{
		clock: clock,
		script: []string{
			answerLater,
			answerDropWaitRegistered,
			answerDropWaitRegistered,
			answerDropWaitRegistered,
		},
		hello: make(chan proto.Hello, 1),
	}
	srv := httptest.NewServer(cp)
	t.Cleanup(srv.Close)

	var logMu sync.Mutex
	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&syncStringWriter{mu: &logMu, b: &logBuf}, nil))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := newTestAgent(t, Config{
		ServerURL: srv.URL, Token: "node-token",
		Driver: recording.New(filepath.Join(t.TempDir(), "calls.jsonl")),
		Prober: &gpu.FixedProber{VendorName: "nvidia"},
	})
	a.log = logger
	a.now = clock.Now
	a.wait = func(ctx context.Context, d time.Duration) bool {
		clock.Advance(d)
		return ctx.Err() == nil
	}

	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	select {
	case <-cp.hello:
		cancel()
	case err := <-done:
		t.Fatalf("Run returned before handshake: %v", err)
	case <-time.After(30 * time.Second):
		cancel()
		t.Fatal("agent did not finish scripted reconnect sequence")
	}
	<-done

	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()

	var reconnectingLines []string
	var transportWarns int
	for line := range strings.SplitSeq(logs, "\n") {
		if strings.Contains(line, "msg=reconnecting") {
			reconnectingLines = append(reconnectingLines, line)
		}
		if strings.Contains(line, `level=WARN`) && strings.Contains(line, `msg="connection ended"`) && strings.Contains(line, `reason=transport`) {
			transportWarns++
		}
	}
	if len(reconnectingLines) != 4 {
		t.Fatalf("expected 4 reconnecting lines, got %d:\n%s", len(reconnectingLines), logs)
	}
	if !strings.Contains(reconnectingLines[0], "reason=ws_upgrade") || !strings.Contains(reconnectingLines[0], "stage=ws_upgrade") || !strings.Contains(reconnectingLines[0], "refusal=no_business_generation") {
		t.Fatalf("first reconnecting line missing ws_upgrade reason/stage/refusal: %s", reconnectingLines[0])
	}
	for i := 1; i < 4; i++ {
		if !strings.Contains(reconnectingLines[i], "reason=transport") || !strings.Contains(reconnectingLines[i], "stage=wait_registered") {
			t.Fatalf("reconnecting line %d missing wait_registered transport reason/stage: %s", i, reconnectingLines[i])
		}
	}
	// Repeated Warn records stay rate-limited to once a minute (selflog protection).
	if transportWarns != 1 {
		t.Fatalf("expected 1 rate-limited WARN for repeated transport failures, got %d:\n%s", transportWarns, logs)
	}
}

type syncStringWriter struct {
	mu *sync.Mutex
	b  *strings.Builder
}

func (w *syncStringWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}
