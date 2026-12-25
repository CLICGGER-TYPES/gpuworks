//go:build linux && dqlite

package app

import (
	"bufio"
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-809 (a): a single failed reach probe (failures == 1, no route-down
// verdict) calls transport.CloseIdleConnections() on the forwarding transport
// per ADR 0106. That cleanup must only close idle sockets and never tear down
// an active in-flight forwarded response body with "use of closed network
// connection".
func TestSingleFailedReachProbeDoesNotCloseInFlightForwardedResponseBody(t *testing.T) {
	c := newUnprobedForwardCluster(t, 1, 2)
	c.lead(1)

	leader, follower := c.members[1], c.members[2]
	started, release := make(chan struct{}), make(chan struct{})
	const part1 = "header-already-sent\n"
	const part2 = "remaining-chat-completion-body-bytes-payload\n"
	const fullBody = part1 + part2

	leader.forward.mu.Lock()
	leader.forward.local = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/warmup" {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok")
			return
		}
		flusher, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", strconv.Itoa(len(fullBody)))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, part1)
		if flusher != nil {
			flusher.Flush()
		}
		close(started)
		<-release
		_, _ = io.WriteString(w, part2)
		if flusher != nil {
			flusher.Flush()
		}
	})
	leader.forward.mu.Unlock()

	type result struct {
		status int
		body   string
		err    error
	}
	firstLine := make(chan string, 1)
	done := make(chan result, 1)
	go func() {
		resp, err := http.Get(follower.public.URL + "/v1/chat/completions")
		if err != nil {
			done <- result{err: err}
			return
		}
		defer resp.Body.Close()
		reader := bufio.NewReader(resp.Body)
		line, err := reader.ReadString('\n')
		if err != nil {
			done <- result{status: resp.StatusCode, body: line, err: err}
			return
		}
		firstLine <- line
		rest, err := io.ReadAll(reader)
		done <- result{status: resp.StatusCode, body: line + string(rest), err: err}
	}()

	<-started
	if got := <-firstLine; got != part1 {
		t.Fatalf("first chunk = %q, want %q", got, part1)
	}

	// Open a second request so there is also an idle socket pooled beside the
	// active stream.
	if status, body, _ := forwardGet(t, follower.public.URL+"/warmup"); status != http.StatusOK || body != "ok" {
		t.Fatalf("warmup = %d %q, want 200 ok", status, body)
	}

	// Cause a single reach probe to fail with 403 (reachOtherFailure) without
	// reaching memberReachFailuresDown, exercising probeLeader's
	// CloseIdleConnections() path on the same transport while the stream is
	// mid-body. Because the in-flight connection already passed per-connection
	// admission, only a newly dialed probe connection sees the 403.
	if transport, ok := follower.forward.proxyTo(1).Transport.(*http.Transport); ok {
		transport.CloseIdleConnections()
	}
	var rejected atomic.Int32
	leader.forward.mu.Lock()
	origAuth := leader.forward.authorize
	leader.forward.authorize = func(ctx context.Context, cert *x509.Certificate) error {
		if rejected.Add(1) == 1 {
			return errors.New("transient probe admission rejection")
		}
		return origAuth(ctx, cert)
	}
	leader.forward.mu.Unlock()

	follower.forward.probeLeaderOnce(context.Background(), 1)

	reach := follower.forward.reach.Load()
	if reach == nil || reach.leader != 1 || reach.failures != 1 || reach.down {
		t.Fatalf("reach verdict after single failed probe = %+v, want leader=1 failures=1 down=false", reach)
	}

	// A follow-up healthy probe clears the failure count; still no down verdict.
	follower.forward.probeLeaderOnce(context.Background(), 1)
	if reach := follower.forward.reach.Load(); reach == nil || reach.failures != 0 || reach.down {
		t.Fatalf("reach verdict after recovery probe = %+v, want failures=0 down=false", reach)
	}

	close(release)
	res := <-done
	if res.err != nil || res.status != http.StatusOK || res.body != fullBody {
		t.Fatalf("in-flight forwarded response = %+v, want complete 200 body %q", res, fullBody)
	}
}

// GWKS-809 (b): if a follower's leader observation momentarily ages out (for
// example during a storage stall such as a slow_log_write) while an accepted
// forwarded response is copying its body from that leader, a confirmed
// membership snapshot omitting the leader must not drop its route or call
// closeAll() on its active member-route connections.
func TestStaleLeaderObservationSnapshotDoesNotCloseInFlightForwardedResponseBody(t *testing.T) {
	c := newUnprobedForwardCluster(t, 1, 2, 3)
	c.lead(1)

	leader, follower := c.members[1], c.members[2]
	started, release := make(chan struct{}), make(chan struct{})
	const part1 = "headers-sent\n"
	const part2 = "body-after-stale-observation\n"
	const fullBody = part1 + part2

	leader.forward.mu.Lock()
	leader.forward.local = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", strconv.Itoa(len(fullBody)))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, part1)
		if flusher != nil {
			flusher.Flush()
		}
		close(started)
		<-release
		_, _ = io.WriteString(w, part2)
		if flusher != nil {
			flusher.Flush()
		}
	})
	leader.forward.mu.Unlock()

	if follower.forward.proxyTo(3) == nil {
		t.Fatal("expected proxy to non-leader member 3 before snapshot")
	}

	type result struct {
		status int
		body   string
		err    error
	}
	firstLine := make(chan string, 1)
	done := make(chan result, 1)
	go func() {
		resp, err := http.Get(follower.public.URL + "/v1/chat/completions")
		if err != nil {
			done <- result{err: err}
			return
		}
		defer resp.Body.Close()
		reader := bufio.NewReader(resp.Body)
		line, err := reader.ReadString('\n')
		if err != nil {
			done <- result{status: resp.StatusCode, body: line, err: err}
			return
		}
		firstLine <- line
		rest, err := io.ReadAll(reader)
		done <- result{status: resp.StatusCode, body: line + string(rest), err: err}
	}()

	<-started
	if got := <-firstLine; got != part1 {
		t.Fatalf("first chunk = %q, want %q", got, part1)
	}

	// Age out follower's observation of leader 1 while keeping lastObservedLeader == 1.
	follower.leader.Store(0)
	follower.forward.observed.Store(&memberLeaderObservation{leader: 1, at: time.Now().Add(-time.Hour)})
	if _, known := follower.forward.observedLeader(); known {
		t.Fatal("expected follower leader observation to be stale")
	}
	if got := follower.forward.lastObservedLeader(); got != 1 {
		t.Fatalf("lastObservedLeader = %d, want 1", got)
	}

	oldProxy := follower.forward.proxyTo(1)
	// Deliver a membership snapshot omitting both stale leader 1 and member 3.
	follower.forward.routeMembers([]store.ClusterTransportMember{
		{ID: 2, Address: databaseAddressOf(t, follower.route.Addr().String()), Role: "voter"},
	})
	if follower.forward.proxyTo(1) != oldProxy {
		t.Fatal("routeMembers dropped the stale target leader's proxy and connections")
	}
	if follower.forward.proxyTo(3) != nil {
		t.Fatal("routeMembers did not drop removed non-leader member 3")
	}

	close(release)
	res := <-done
	if res.err != nil || res.status != http.StatusOK || res.body != fullBody {
		t.Fatalf("in-flight forwarded response after stale-observation snapshot = %+v, want complete 200 body %q", res, fullBody)
	}
}

// GWKS-809 (c): closeFormerRouteTo refuses to tear down dialed connections to
// the current leader target (whether fresh or stale last-observed), keeping
// active forwarded response bodies intact.
func TestFormerLeaderRouteCloseRefusesCurrentLeaderTarget(t *testing.T) {
	c := newUnprobedForwardCluster(t, 1, 2)
	c.lead(1)

	leader, follower := c.members[1], c.members[2]
	started, release := make(chan struct{}), make(chan struct{})
	const part1 = "first\n"
	const part2 = "second\n"
	const fullBody = part1 + part2

	leader.forward.mu.Lock()
	leader.forward.local = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", strconv.Itoa(len(fullBody)))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, part1)
		if flusher != nil {
			flusher.Flush()
		}
		close(started)
		<-release
		_, _ = io.WriteString(w, part2)
		if flusher != nil {
			flusher.Flush()
		}
	})
	leader.forward.mu.Unlock()

	type result struct {
		status int
		body   string
		err    error
	}
	firstLine := make(chan string, 1)
	done := make(chan result, 1)
	go func() {
		resp, err := http.Get(follower.public.URL + "/v1/chat/completions")
		if err != nil {
			done <- result{err: err}
			return
		}
		defer resp.Body.Close()
		reader := bufio.NewReader(resp.Body)
		line, err := reader.ReadString('\n')
		if err != nil {
			done <- result{status: resp.StatusCode, body: line, err: err}
			return
		}
		firstLine <- line
		rest, err := io.ReadAll(reader)
		done <- result{status: resp.StatusCode, body: line + string(rest), err: err}
	}()

	<-started
	if got := <-firstLine; got != part1 {
		t.Fatalf("first chunk = %q, want %q", got, part1)
	}

	if closed := follower.forward.closeFormerRouteTo(1); closed != 0 {
		t.Fatalf("closeFormerRouteTo(current leader 1) closed %d connections, want 0", closed)
	}

	close(release)
	res := <-done
	if res.err != nil || res.status != http.StatusOK || res.body != fullBody {
		t.Fatalf("in-flight forwarded response = %+v, want complete 200 body %q", res, fullBody)
	}
}
