//go:build linux && dqlite

package app

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// databaseAddressOf is the database address whose session address is the
// route listener's address: the session address is the database port plus
// one (sessionMemberAddress).
func databaseAddressOf(t *testing.T, route string) string {
	t.Helper()
	host, port, err := net.SplitHostPort(route)
	if err != nil {
		t.Fatal(err)
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 2 {
		t.Fatalf("route %q has no database port below it", route)
	}
	return net.JoinHostPort(host, strconv.Itoa(number-1))
}

// A member whose routes were noted before a third member joined (a restored
// seed that took two new members, an expansion) reaches that member once it
// leads, from the membership it confirms, without a restart (GWKS-755).
func TestMemberForwardReachesALeaderThatJoinedAfterItsRoutesWereNoted(t *testing.T) {
	var confirmed atomic.Pointer[[]store.ClusterTransportMember]
	c := newForwardClusterWith(t, func(m *forwardMember) {
		if m.id != 1 {
			return
		}
		m.forward.members = func() ([]store.ClusterTransportMember, bool) {
			list := confirmed.Load()
			if list == nil {
				return nil, false
			}
			return slices.Clone(*list), true
		}
	}, 1, 2, 3)
	seed := c.members[1]
	// The seed opened its database alone: its routes name members 1 and 2
	// at most, never the member that joined after it.
	seed.forward.mu.Lock()
	delete(seed.forward.routes, 3)
	seed.forward.mu.Unlock()

	c.lead(3)
	status, body, _ := forwardGet(t, seed.public.URL+"/before")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("a member without a route to the leader answered %d %q; the test no longer starts from the reported gap", status, body)
	}

	members := []store.ClusterTransportMember{}
	for _, id := range []uint64{1, 2, 3} {
		members = append(members, store.ClusterTransportMember{ID: id, Address: databaseAddressOf(t, c.members[id].route.Addr().String()), Role: "voter"})
	}
	confirmed.Store(&members)
	deadline := time.Now().Add(15 * time.Second)
	for {
		status, body, header := forwardGet(t, seed.public.URL+"/after")
		if status == http.StatusOK && header.Get("X-Served-By") == "3" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the member never reached the leader that joined after it: last answer %d %q", status, body)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The route table is the confirmed membership: a member that joins is
// added, one that moves is moved and its proxy and connections dropped, one
// that leaves is removed. A list that repeats the table changes nothing, so
// a renewal every two seconds does not drop live connections; a list that
// does not name this member changes nothing either.
func TestMemberRoutesFollowTheConfirmedMembership(t *testing.T) {
	f := newMemberForward(nil, newBusinessRefusals(), nil, nil, nil)
	f.SetMemberIdentity(1, nil)
	f.SetMemberRoute(1, "127.0.0.1:9001")
	f.SetMemberRoute(2, "10.0.0.2:8001")
	f.peerTLS = func(context.Context, uint64, string) (*tls.Config, error) {
		return &tls.Config{MinVersion: tls.VersionTLS13}, nil
	}
	member := func(id uint64, address string) store.ClusterTransportMember {
		return store.ClusterTransportMember{ID: id, Address: address, Role: "voter"}
	}
	routes := func() map[uint64]string {
		f.mu.Lock()
		defer f.mu.Unlock()
		out := map[uint64]string{}
		for id, address := range f.routes {
			out[id] = address
		}
		return out
	}
	want := func(step string, expected map[uint64]string) {
		t.Helper()
		got := routes()
		if len(got) != len(expected) {
			t.Fatalf("%s: routes %v, want %v", step, got, expected)
		}
		for id, address := range expected {
			if got[id] != address {
				t.Fatalf("%s: routes %v, want %v", step, got, expected)
			}
		}
	}

	f.routeMembers([]store.ClusterTransportMember{member(1, "127.0.0.1:9000"), member(2, "10.0.0.2:8000"), member(3, "10.0.0.3:8000")})
	want("a member joins", map[uint64]string{1: "127.0.0.1:9001", 2: "10.0.0.2:8001", 3: "10.0.0.3:8001"})

	kept := f.proxyTo(2)
	if kept == nil {
		t.Fatal("no proxy to a routed member")
	}
	f.routeMembers([]store.ClusterTransportMember{member(1, "127.0.0.1:9000"), member(2, "10.0.0.2:8000"), member(3, "10.0.0.3:8000")})
	if f.proxyTo(2) != kept {
		t.Fatal("a renewal that repeats the membership dropped the proxy to an unchanged member")
	}

	moved := f.proxyTo(3)
	f.routeMembers([]store.ClusterTransportMember{member(1, "127.0.0.1:9000"), member(2, "10.0.0.2:8000"), member(3, "10.0.0.30:8000")})
	want("a member moves", map[uint64]string{1: "127.0.0.1:9001", 2: "10.0.0.2:8001", 3: "10.0.0.30:8001"})
	if f.proxyTo(3) == moved {
		t.Fatal("the proxy to a member that moved still dials its old address")
	}

	f.routeMembers([]store.ClusterTransportMember{member(2, "10.0.0.2:8000"), member(3, "10.0.0.30:8000")})
	want("a list without this member", map[uint64]string{1: "127.0.0.1:9001", 2: "10.0.0.2:8001", 3: "10.0.0.30:8001"})
	f.routeMembers(nil)
	want("an empty list", map[uint64]string{1: "127.0.0.1:9001", 2: "10.0.0.2:8001", 3: "10.0.0.30:8001"})

	f.routeMembers([]store.ClusterTransportMember{member(1, "127.0.0.1:9000"), member(3, "10.0.0.30:8000")})
	want("a member leaves", map[uint64]string{1: "127.0.0.1:9001", 3: "10.0.0.30:8001"})
	if f.proxyTo(2) != nil {
		t.Fatal("a member that left still has a proxy")
	}
	f.mu.Lock()
	_, dialed := f.dialed[2]
	f.mu.Unlock()
	if dialed {
		t.Fatal("a member that left still has its dialed connections tracked")
	}
}

func countRouteConns(set *memberRouteConns) int {
	if set == nil {
		return 0
	}
	set.mu.Lock()
	defer set.mu.Unlock()
	return len(set.conns)
}

func waitRouteConns(t *testing.T, set *memberRouteConns, want int, desc string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := countRouteConns(set); got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: tracked connections = %d, want %d", desc, countRouteConns(set), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// GWKS-1144 (a): when confirmed membership reports a new address for a member
// (moved), routeMembers replaces its proxy and closes only the old transport's
// idle connections. An in-flight forwarded multi-chunk response finishes
// intact, after which the old transport closes that connection too.
func TestMemberForwardMoveClosesOnlyIdleConnectionsAndKeepsInFlightResponse(t *testing.T) {
	c := newUnprobedForwardCluster(t, 1, 2, 3)
	c.lead(1)

	leader, follower := c.members[1], c.members[2]
	idleStarted, activeStarted := make(chan struct{}), make(chan struct{})
	releaseIdle, releaseActive := make(chan struct{}), make(chan struct{})
	leader.forward.mu.Lock()
	leader.forward.local = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "part-1\n")
		if flusher != nil {
			flusher.Flush()
		}
		switch r.URL.Query().Get("slot") {
		case "idle":
			close(idleStarted)
			<-releaseIdle
		case "active":
			close(activeStarted)
			<-releaseActive
		}
		_, _ = io.WriteString(w, "part-2\n")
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
	startStream := func(slot string) (<-chan string, <-chan result) {
		firstLine := make(chan string, 1)
		done := make(chan result, 1)
		go func() {
			resp, err := http.Get(follower.public.URL + "/stream?slot=" + slot)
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
		return firstLine, done
	}

	// Open two concurrent forwarded streams so the old transport pools two
	// connections; finish the first so one is idle while the second is in flight.
	idleFirst, idleDone := startStream("idle")
	activeFirst, activeDone := startStream("active")
	<-idleStarted
	<-activeStarted
	if got := <-idleFirst; got != "part-1\n" {
		t.Fatalf("idle stream first chunk = %q", got)
	}
	if got := <-activeFirst; got != "part-1\n" {
		t.Fatalf("active stream first chunk = %q", got)
	}
	close(releaseIdle)
	if res := <-idleDone; res.err != nil || res.status != http.StatusOK || res.body != "part-1\npart-2\n" {
		t.Fatalf("idle warmup stream = %+v", res)
	}

	oldProxy := follower.forward.proxyTo(1)
	follower.forward.mu.Lock()
	oldDialed := follower.forward.dialed[1]
	follower.forward.mu.Unlock()
	if got := countRouteConns(oldDialed); got != 2 {
		t.Fatalf("tracked connections before move = %d, want 2 (1 idle + 1 in-flight)", got)
	}

	// Move leader 1 to a new address in the confirmed membership snapshot.
	follower.forward.routeMembers([]store.ClusterTransportMember{
		{ID: 1, Address: "127.0.0.1:19990", Role: "voter"},
		{ID: 2, Address: databaseAddressOf(t, follower.route.Addr().String()), Role: "voter"},
		{ID: 3, Address: databaseAddressOf(t, c.members[3].route.Addr().String()), Role: "voter"},
	})
	if follower.forward.proxyTo(1) == oldProxy {
		t.Fatal("routeMembers did not replace the proxy after the member moved")
	}
	// The idle connection closes immediately while the in-flight one stays open.
	waitRouteConns(t, oldDialed, 1, "after move with one stream in flight")

	// Let the in-flight response complete; it must arrive intact without truncation.
	close(releaseActive)
	res := <-activeDone
	if res.err != nil || res.status != http.StatusOK || res.body != "part-1\npart-2\n" {
		t.Fatalf("in-flight stream during move = %+v, want complete 200 response", res)
	}
	// Once the in-flight response ends, the old transport closes that connection too.
	waitRouteConns(t, oldDialed, 0, "after in-flight stream finished on moved proxy")
}

// GWKS-1144 (b): a confirmed membership snapshot that omits the currently
// observed leader must not drop the leader's route or close its connections, so
// in-flight forwarded responses finish intact and follow-up requests still reach
// the leader, while a removed non-leader member's route is still dropped.
func TestMemberForwardSnapshotOmittingObservedLeaderKeepsLeaderRouteAndInFlightResponse(t *testing.T) {
	c := newUnprobedForwardCluster(t, 1, 2, 3)
	c.lead(1)

	leader, follower := c.members[1], c.members[2]
	started, release := make(chan struct{}), make(chan struct{})
	leader.forward.mu.Lock()
	leader.forward.local = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/after" {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok")
			return
		}
		flusher, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "part-1\n")
		if flusher != nil {
			flusher.Flush()
		}
		close(started)
		<-release
		_, _ = io.WriteString(w, "part-2\n")
		if flusher != nil {
			flusher.Flush()
		}
	})
	leader.forward.mu.Unlock()

	// Ensure non-leader member 3 also has a proxy so we verify non-leaders are still removed.
	if follower.forward.proxyTo(3) == nil {
		t.Fatal("expected a proxy to member 3 before snapshot")
	}

	firstLine := make(chan string, 1)
	done := make(chan struct {
		status int
		body   string
		err    error
	}, 1)
	go func() {
		resp, err := http.Get(follower.public.URL + "/stream")
		if err != nil {
			done <- struct {
				status int
				body   string
				err    error
			}{err: err}
			return
		}
		defer resp.Body.Close()
		reader := bufio.NewReader(resp.Body)
		line, err := reader.ReadString('\n')
		if err != nil {
			done <- struct {
				status int
				body   string
				err    error
			}{status: resp.StatusCode, body: line, err: err}
			return
		}
		firstLine <- line
		rest, err := io.ReadAll(reader)
		done <- struct {
			status int
			body   string
			err    error
		}{status: resp.StatusCode, body: line + string(rest), err: err}
	}()

	<-started
	if got := <-firstLine; got != "part-1\n" {
		t.Fatalf("first chunk = %q", got)
	}

	oldProxy := follower.forward.proxyTo(1)
	follower.forward.mu.Lock()
	oldRoute := follower.forward.routes[1]
	follower.forward.mu.Unlock()

	// Deliver a snapshot naming follower 2 only (omitting both observed leader 1 and member 3).
	follower.forward.routeMembers([]store.ClusterTransportMember{
		{ID: 2, Address: databaseAddressOf(t, follower.route.Addr().String()), Role: "voter"},
	})

	follower.forward.mu.Lock()
	keptRoute := follower.forward.routes[1]
	follower.forward.mu.Unlock()
	if keptRoute != oldRoute || follower.forward.proxyTo(1) != oldProxy {
		t.Fatalf("snapshot omitting observed leader altered its route/proxy: route=%q want %q", keptRoute, oldRoute)
	}
	if follower.forward.proxyTo(3) != nil {
		t.Fatal("snapshot omitting non-leader member 3 did not drop its route")
	}

	close(release)
	res := <-done
	if res.err != nil || res.status != http.StatusOK || res.body != "part-1\npart-2\n" {
		t.Fatalf("in-flight stream during leader-omitting snapshot = %+v, want complete 200 response", res)
	}
	if status, body, _ := forwardGet(t, follower.public.URL+"/after"); status != http.StatusOK || strings.TrimSpace(body) != "ok" {
		t.Fatalf("follow-up request after leader-omitting snapshot = %d %q, want 200 ok", status, body)
	}
}
