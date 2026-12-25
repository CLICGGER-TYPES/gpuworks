//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Any HTTP answer from a peer counts, whatever its status; a peer that does
// not answer does not. Half of the other members must answer, and the check
// ends with its context however the peers behave.
func TestPeersAnswerCountsAnyHTTPAnswer(t *testing.T) {
	answer := func(status int) *httptest.Server {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != materialPeerContactPath {
				t.Errorf("asked %s", r.URL.Path)
			}
			w.WriteHeader(status)
		}))
		t.Cleanup(server.Close)
		return server
	}
	hang := make(chan struct{})
	hanging := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(hang); hanging.Close() })
	closed := httptest.NewTLSServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()

	clients := map[string]*http.Client{}
	member := func(id uint64, server *httptest.Server, url string) store.ClusterTransportMember {
		if server != nil {
			url = server.URL
			clients[url] = server.Client()
		} else {
			clients[url] = &http.Client{}
		}
		return store.ClusterTransportMember{ID: id, EnrollmentOrigin: url}
	}
	self := store.ClusterTransportMember{ID: 1, EnrollmentOrigin: "https://self.invalid"}
	notFound, unavailable := member(2, answer(http.StatusNotFound), ""), member(3, answer(http.StatusServiceUnavailable), "")
	down, silent := member(4, nil, closedURL), member(5, hanging, "")
	client := func(peer store.ClusterTransportMember) (*http.Client, error) {
		return clients[peer.EnrollmentOrigin], nil
	}
	for _, tc := range []struct {
		name    string
		members []store.ClusterTransportMember
		want    bool
		// failed names each peer that did not answer.
		failed []string
	}{
		{"a 404 from one of two", []store.ClusterTransportMember{self, notFound, down}, true, []string{"member 4 "}},
		{"a 503 from one of two", []store.ClusterTransportMember{self, unavailable, silent}, true, []string{"member 5 "}},
		{"neither of two", []store.ClusterTransportMember{self, down, silent}, false, []string{"member 4 ", "member 5 "}},
		{"one of four is not half", []store.ClusterTransportMember{self, notFound, down, silent, member(6, nil, closedURL)}, false, []string{"member 4 ", "member 5 ", "member 6 "}},
		{"two of four", []store.ClusterTransportMember{self, notFound, unavailable, down, silent}, true, []string{"member 4 ", "member 5 "}},
		{"alone", []store.ClusterTransportMember{self}, false, []string{"no peer to ask"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			started := time.Now()
			got, failures := askPeersForContact(ctx, tc.members, self.ID, client)
			if got != tc.want {
				t.Fatalf("peers answered=%v, want %v (failures %q)", got, tc.want, failures)
			}
			slices.Sort(failures)
			if len(failures) != len(tc.failed) {
				t.Fatalf("failures %q, want one for each of %q", failures, tc.failed)
			}
			for i, prefix := range tc.failed {
				if !strings.HasPrefix(failures[i], prefix) {
					t.Fatalf("failures %q, want one for each of %q", failures, tc.failed)
				}
			}
			if took := time.Since(started); took > 5*time.Second {
				t.Fatalf("the check took %s past its context", took)
			}
		})
	}
}

// While the peers stay silent the contact check runs about twice per interval
// (the background recheck and the check after each result); the member warns
// about it once per interval, and again once a whole interval has passed.
func TestPeerSilenceWarnsOncePerInterval(t *testing.T) {
	const interval = 10 * time.Second
	clock := &materialTestClock{now: time.Unix(1000, 0)}
	var logs bytes.Buffer
	a := &App{log: slog.New(slog.NewTextHandler(&logs, nil))}
	contact := a.peersAnswer(clock.Now, interval)
	warnings := func() int { return strings.Count(logs.String(), "cluster peers did not answer this member") }
	for _, step := range []struct {
		advance time.Duration
		want    int
	}{
		{0, 1},
		{interval / 2, 1},
		{interval/2 - time.Nanosecond, 1},
		{time.Nanosecond, 2},
		{0, 2},
		{interval, 3},
	} {
		clock.Advance(step.advance)
		if contact(t.Context()) {
			t.Fatal("a member without a store found its peers answering")
		}
		if got := warnings(); got != step.want {
			t.Fatalf("after %s: %d warnings, want %d; log:\n%s", clock.Now().Sub(time.Unix(1000, 0)), got, step.want, logs.String())
		}
	}
	if !strings.Contains(logs.String(), "reason=store_unavailable") {
		t.Fatalf("warning without its reason:\n%s", logs.String())
	}
}

// Once enough peers answer to form a majority, a hanging/blackholed follower
// must not hold the peer-contact check until the full retry-interval context
// timeout (GWKS-910).
func TestPeersAnswerCancelsHangingPeerOnceMajorityAnswers(t *testing.T) {
	fast := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(fast.Close)
	hang := make(chan struct{})
	silent := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(hang); silent.Close() })

	clients := map[string]*http.Client{
		fast.URL:   fast.Client(),
		silent.URL: silent.Client(),
	}
	members := []store.ClusterTransportMember{
		{ID: 1, EnrollmentOrigin: "https://self.invalid"},
		{ID: 2, EnrollmentOrigin: fast.URL},
		{ID: 3, EnrollmentOrigin: silent.URL},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := time.Now()
	got, failures := askPeersForContact(ctx, members, 1, func(peer store.ClusterTransportMember) (*http.Client, error) {
		return clients[peer.EnrollmentOrigin], nil
	})
	took := time.Since(started)
	if !got {
		t.Fatalf("askPeersForContact = false, want true (failures %q)", failures)
	}
	if took > 1500*time.Millisecond {
		t.Fatalf("askPeersForContact waited %s on a hanging peer after majority answered, want prompt return near %s", took, materials.PeerContactQuorumGrace)
	}
}
