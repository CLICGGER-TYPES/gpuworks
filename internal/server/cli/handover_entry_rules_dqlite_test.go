//go:build linux && dqlite && hamatrix

package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

// The entry in front of the handover matrix's members is the load balancer
// the deployment requirement describes: it health-checks readyz with fall
// and rise, sends a connection to the first member in order in its pool, and
// with no member in the pool closes the connection.
//
//	go test -tags=dqlite,nosqlite3,hamatrix ./internal/server/cli -count=1 -run '^Test(HandoverEntry|EntryCheck)'

// fastCheck is the reference check's shape on a short timer.
var fastCheck = entryCheck{inter: 50 * time.Millisecond, timeout: 200 * time.Millisecond, fall: 2, rise: 2}

// entryMember answers readyz with ready's status (or never, while hang is
// set), takes an agent connect request with 101 and holds it until the
// client goes (or refuses it with 503, while refuse is set), and answers
// every other request with its name.
type entryMember struct {
	name   string
	ready  atomic.Int32
	hang   atomic.Bool
	refuse atomic.Bool
	checks atomic.Int64
	served atomic.Int64
	server *httptest.Server
}

func newEntryMember(t *testing.T, name string, ready int) *entryMember {
	t.Helper()
	m := &entryMember{name: name}
	m.ready.Store(int32(ready))
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/readyz":
			m.checks.Add(1)
			if m.hang.Load() {
				<-r.Context().Done()
				return
			}
			w.WriteHeader(int(m.ready.Load()))
		case "/api/v1/agent/connect":
			m.served.Add(1)
			if m.refuse.Load() {
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			_, _ = io.Copy(io.Discard, conn)
		default:
			m.served.Add(1)
			_, _ = io.WriteString(w, m.name)
		}
	}))
	t.Cleanup(m.server.Close)
	return m
}

func (m *entryMember) address() string { return strings.TrimPrefix(m.server.URL, "http://") }

// checked waits until the entry has checked m n more times.
func (m *entryMember) checked(t *testing.T, n int64) {
	t.Helper()
	want := m.checks.Load() + n
	await(t, fmt.Sprintf("%d more checks of %s", n, m.name), func() bool { return m.checks.Load() >= want })
}

// await polls ok for up to 10 s.
func await(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen", what)
		}
	}
}

// entryLog keeps what an entry logs.
type entryLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *entryLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

// awaitLogged waits until the lines logged with prefix are want: the entry
// logs a change after it has made it.
func (l *entryLog) awaitLogged(t *testing.T, prefix string, want ...string) {
	t.Helper()
	await(t, fmt.Sprintf("the log lines %q", want), func() bool { return slices.Equal(l.about(prefix), want) })
	if got := l.about(prefix); !slices.Equal(got, want) {
		t.Fatalf("logged %q, want %q", got, want)
	}
}

// about is the logged lines that begin with prefix, with the time cut off.
func (l *entryLog) about(prefix string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, line := range l.lines {
		if strings.HasPrefix(line, prefix) {
			at := strings.Index(line, " at ")
			colon := strings.Index(line[at+4:], ": ")
			if colon < 0 {
				out = append(out, line[:at])
			} else {
				out = append(out, line[:at]+line[at+4+colon:])
			}
		}
	}
	return out
}

// startEntry is an entry with fastCheck in front of members, logging into
// the returned log.
func startEntry(t *testing.T, check entryCheck, members ...*entryMember) (*handoverEntry, *entryLog) {
	t.Helper()
	var addresses []string
	names := map[string]string{}
	for _, m := range members {
		addresses = append(addresses, m.address())
		names[m.address()] = m.name
	}
	log := &entryLog{}
	e, stop := startHandoverEntry(t, addresses, names, check, log.logf)
	t.Cleanup(stop)
	return e, log
}

// through asks the entry once for a page and says which member answered.
func through(t *testing.T, e *handoverEntry) string {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Get(e.url() + "/api/v1/storages")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

// closedOrReset is the end of a read on a connection the entry closed: an
// end of file, or a reset when the entry closed it with the request unread.
func closedOrReset(err error) bool { return err == nil || errors.Is(err, syscall.ECONNRESET) }

func awaitUp(t *testing.T, e *handoverEntry, m *entryMember, up bool) {
	t.Helper()
	await(t, fmt.Sprintf("%s in the pool: %v", m.name, up), func() bool { return e.isUp(m.address()) == up })
}

func TestEntryCheckFollowsTheStorageTier(t *testing.T) {
	for tier, want := range map[storagetier.Tier]entryCheck{
		storagetier.Standard:    {inter: 2 * time.Second, timeout: 2 * time.Second, fall: 2, rise: 2},
		storagetier.SlowStorage: {inter: 2 * time.Second, timeout: 2 * time.Second, fall: 3, rise: 2},
		"slow-storage@160ms":    {inter: 2 * time.Second, timeout: 2 * time.Second, fall: 3, rise: 2},
	} {
		if got := entryCheckFor(tier); got != want {
			t.Errorf("%s: %+v, want %+v", tier, got, want)
		}
	}
}

// The order the entry prefers and its pool combine: a connection goes to the
// first member in order that is in the pool.
func TestHandoverEntryGoesToTheFirstMemberInItsPool(t *testing.T) {
	a := newEntryMember(t, "a", http.StatusServiceUnavailable)
	b := newEntryMember(t, "b", http.StatusOK)
	e, _ := startEntry(t, fastCheck, a, b)
	awaitUp(t, e, a, false)
	if got := through(t, e); got != "b" {
		t.Fatalf("a is not ready: answered by %q, want b", got)
	}
	a.ready.Store(http.StatusOK)
	awaitUp(t, e, a, true)
	if got := through(t, e); got != "a" {
		t.Fatalf("a is first and in the pool: answered by %q", got)
	}
	e.prefer([]string{b.address(), a.address()})
	if got := through(t, e); got != "b" {
		t.Fatalf("b is preferred and in the pool: answered by %q", got)
	}
	b.ready.Store(http.StatusServiceUnavailable)
	awaitUp(t, e, b, false)
	if got := through(t, e); got != "a" {
		t.Fatalf("the preferred b left the pool: answered by %q, want a", got)
	}
}

// With no member in the pool the entry has removed them all: a connection is
// closed without a byte and reaches no member, so the client never sees a
// member's 503.
func TestHandoverEntryClosesAConnectionWhenNoMemberIsInItsPool(t *testing.T) {
	a := newEntryMember(t, "a", http.StatusServiceUnavailable)
	b := newEntryMember(t, "b", http.StatusServiceUnavailable)
	e, log := startEntry(t, fastCheck, a, b)
	a.checked(t, 3)
	b.checked(t, 3)
	conn, err := net.Dial("tcp", e.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "GET /api/v1/storages HTTP/1.1\r\nHost: entry\r\n\r\n")
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, err := io.ReadAll(conn)
	if len(got) != 0 || !closedOrReset(err) {
		t.Fatalf("the connection got %q (%v), want it closed without a byte", got, err)
	}
	if n := a.served.Load() + b.served.Load(); n != 0 {
		t.Fatalf("%d requests reached a member", n)
	}
	if lines := log.about("entry: no member in the pool"); len(lines) != 1 {
		t.Fatalf("logged %q, want one closed connection", lines)
	}
}

// A member that was in the pool and is killed stays in it until fall checks
// have failed; meanwhile its refused dial sends the connection to the next
// member in the pool.
func TestHandoverEntryKeepsAKilledMemberUntilFallChecksFail(t *testing.T) {
	a := newEntryMember(t, "a", http.StatusOK)
	b := newEntryMember(t, "b", http.StatusOK)
	check := entryCheck{inter: 500 * time.Millisecond, timeout: 200 * time.Millisecond, fall: 2, rise: 2}
	e, log := startEntry(t, check, a, b)
	a.checked(t, 1)
	killed := time.Now()
	a.server.Close()
	if !e.isUp(a.address()) {
		t.Fatal("a left the pool before a failed check")
	}
	if got := through(t, e); got != "b" {
		t.Fatalf("a is gone but still in the pool: answered by %q, want b", got)
	}
	awaitUp(t, e, a, false)
	if stale := time.Since(killed); stale < check.inter {
		t.Fatalf("a left the pool %s after it was killed, before fall checks could fail", stale)
	}
	want := []string{"entry: readyz of a: 200", "entry: readyz of a: no answer"}
	if got := log.about("entry: readyz of a"); len(got) != 2 || got[0] != want[0] || !strings.HasPrefix(got[1], want[1]) {
		t.Fatalf("logged %q, want %q", got, want)
	}
	log.awaitLogged(t, "entry: a ", "entry: a out of the pool")
}

// A member that accepts connections but whose readyz never answers fails its
// checks by the timeout and leaves the pool.
func TestHandoverEntryTakesOutAMemberWhoseReadyzHangs(t *testing.T) {
	a := newEntryMember(t, "a", http.StatusOK)
	b := newEntryMember(t, "b", http.StatusOK)
	e, log := startEntry(t, fastCheck, a, b)
	a.checked(t, 1)
	a.hang.Store(true)
	awaitUp(t, e, a, false)
	if got := through(t, e); got != "b" {
		t.Fatalf("a's readyz hangs: answered by %q, want b", got)
	}
	if got := log.about("entry: readyz of a"); len(got) != 2 || !strings.HasPrefix(got[1], "entry: readyz of a: no answer") {
		t.Fatalf("logged %q", got)
	}
	log.awaitLogged(t, "entry: a ", "entry: a out of the pool")
	a.hang.Store(false)
	awaitUp(t, e, a, true)
	log.awaitLogged(t, "entry: a ", "entry: a out of the pool", "entry: a in the pool")
}

// Cutting a member's connections, as its process ending them does, does not
// change the entry's verdict: the next connection goes to it again.
func TestHandoverEntryCutKeepsTheMemberInThePool(t *testing.T) {
	a := newEntryMember(t, "a", http.StatusOK)
	b := newEntryMember(t, "b", http.StatusOK)
	e, _ := startEntry(t, fastCheck, a, b)
	a.checked(t, 1)
	conn, err := net.Dial("tcp", e.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "GET /api/v1/agent/connect?lane=ctrl HTTP/1.1\r\nHost: entry\r\n\r\n")
	status, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || !strings.HasPrefix(status, "HTTP/1.1 101 ") {
		t.Fatalf("the held connection got %q (%v)", status, err)
	}
	e.cut(a.address())
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadAll(conn); !closedOrReset(err) {
		t.Fatalf("the cut connection did not end: %v", err)
	}
	if !e.isUp(a.address()) {
		t.Fatal("cut took a out of the pool")
	}
	if got := through(t, e); got != "a" {
		t.Fatalf("after the cut: answered by %q, want a", got)
	}
}

// The entry counts the agents' control connections per member: a connect
// without a lane or on the control lane that the member took with 101, not
// the data lane, other requests, or a connect the member refused and the
// client keeps open.
func TestHandoverEntryCountsAgentControlConnections(t *testing.T) {
	a := newEntryMember(t, "a", http.StatusOK)
	e, _ := startEntry(t, fastCheck, a)
	a.checked(t, 1)
	send := func(target string) *bufio.Reader {
		conn, err := net.Dial("tcp", e.listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_, _ = io.WriteString(conn, "GET "+target+" HTTP/1.1\r\nHost: entry\r\n\r\n")
		return bufio.NewReader(conn)
	}
	for _, target := range []string{"/api/v1/agent/connect?lane=ctrl", "/api/v1/agent/connect", "/api/v1/agent/connect?lane=data", "/api/v1/storages"} {
		if status, err := send(target).ReadString('\n'); err != nil {
			t.Fatalf("%s: %v", target, err)
		} else if want := "HTTP/1.1 101 "; strings.Contains(target, "connect") != strings.HasPrefix(status, want) {
			t.Fatalf("%s answered %q", target, status)
		}
	}
	a.refuse.Store(true)
	if status, err := send("/api/v1/agent/connect?lane=ctrl").ReadString('\n'); err != nil || !strings.HasPrefix(status, "HTTP/1.1 503 ") {
		t.Fatalf("the refused connect answered %q (%v)", status, err)
	}
	if got := e.controlConnections(); len(got) != 1 || got[a.address()] != 2 {
		t.Fatalf("control connections %v, want 2 on a", got)
	}
}

// The entry logs a member's readyz only when the answer changes, one line for
// a member that gives no answer however long it stays that way, and each
// change of its verdict.
func TestHandoverEntryLogsEachReadyzChangeOnce(t *testing.T) {
	m := newEntryMember(t, "m", http.StatusServiceUnavailable)
	gone := newEntryMember(t, "gone", http.StatusOK)
	gone.server.Close()
	e, log := startEntry(t, fastCheck, m, gone)
	awaitUp(t, e, m, false)
	m.checked(t, 3)
	m.ready.Store(http.StatusOK)
	awaitUp(t, e, m, true)
	m.ready.Store(http.StatusServiceUnavailable)
	awaitUp(t, e, m, false)
	m.checked(t, 5)
	if got, want := log.about("entry: readyz of m"), []string{"entry: readyz of m: 503", "entry: readyz of m: 200", "entry: readyz of m: 503"}; !slices.Equal(got, want) {
		t.Fatalf("logged %q, want %q", got, want)
	}
	if got := log.about("entry: readyz of gone"); len(got) != 1 || !strings.HasPrefix(got[0], "entry: readyz of gone: no answer") {
		t.Fatalf("logged %q, want one no answer", got)
	}
	log.awaitLogged(t, "entry: m ", "entry: m out of the pool", "entry: m in the pool", "entry: m out of the pool")
	// gone starts in the pool, as every member does, and fall failed checks
	// first failed check takes it out.
	log.awaitLogged(t, "entry: gone ", "entry: gone out of the pool")
}

// A member starts fully in the pool, as HAProxy starts a server by default:
// before its first check it takes connections, and only fall failed checks
// in a row take it out (TestHandoverEntryKeepsAKilledMemberUntilFallChecksFail
// and TestHandoverEntryLogsEachReadyzChangeOnce see it leave after them).
func TestHandoverEntryStartsMembersFullyInThePool(t *testing.T) {
	a := newEntryMember(t, "a", http.StatusServiceUnavailable)
	// The first check hangs until its timeout: until then the entry has no
	// answer from a.
	a.hang.Store(true)
	// One check only: the next is an hour away.
	check := entryCheck{inter: time.Hour, timeout: 2 * time.Second, fall: 2, rise: 2}
	e, log := startEntry(t, check, a)
	if !e.isUp(a.address()) {
		t.Fatal("a member starts out of the pool")
	}
	if got := through(t, e); got != "a" {
		t.Fatalf("before its first check: answered by %q, want a", got)
	}
	await(t, "a's first check fails", func() bool { return len(log.about("entry: readyz of a")) == 1 })
	// The entry logs the answer before it counts it.
	time.Sleep(100 * time.Millisecond)
	if !e.isUp(a.address()) {
		t.Fatal("one failed check took a out of the pool")
	}
	if got := log.about("entry: a "); len(got) != 0 {
		t.Fatalf("logged %q after one failed check", got)
	}
}

// A keep-alive HTTP client whose first request hits a member that refuses with
// 503 and Connection: close opens a new TCP connection on its next request, so
// once readyz takes that member out of the pool the next request reaches a
// ready member instead of reusing a socket pinned to the removed member.
func TestHandoverEntryKeepAliveClientLeavesMemberAfterConnectionCloseRefusal(t *testing.T) {
	a := newEntryMember(t, "a", http.StatusServiceUnavailable)
	a.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/readyz" {
			a.checks.Add(1)
			w.WriteHeader(int(a.ready.Load()))
			return
		}
		a.served.Add(1)
		w.Header().Set("Connection", "close")
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	b := newEntryMember(t, "b", http.StatusOK)
	// Long enough inter that request 1 hits a before fall checks remove it.
	check := entryCheck{inter: 200 * time.Millisecond, timeout: 200 * time.Millisecond, fall: 2, rise: 2}
	e, _ := startEntry(t, check, a, b)

	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{MaxIdleConns: 4, MaxIdleConnsPerHost: 4}}
	t.Cleanup(client.CloseIdleConnections)

	resp1, err := client.Get(e.url() + "/api/v1/storages")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp1.Body)
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusServiceUnavailable || !resp1.Close {
		t.Fatalf("first request: status=%d close=%v, want 503 with Connection: close", resp1.StatusCode, resp1.Close)
	}

	awaitUp(t, e, a, false)

	resp2, err := client.Get(e.url() + "/api/v1/storages")
	if err != nil {
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || string(body2) != "b" {
		t.Fatalf("second request after a left the pool: status=%d body=%q, want 200 b", resp2.StatusCode, body2)
	}
}
