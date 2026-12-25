//go:build linux && dqlite

package app

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// materialVotePeer serves the production batch handler over TLS for one
// member's receiver directory, and returns the client a proof would use:
// one whose TLS verifier is pinned (here: accepts the test certificate).
func materialVotePeer(t *testing.T, memberID uint64, holds map[string][]byte) (string, *http.Client) {
	t.Helper()
	root := t.TempDir()
	for digest, body := range holds {
		dir := filepath.Join(root, digest[:2])
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, digest), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	receiver, err := newMaterialReceiver(root, memberID)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != materialBatchPath {
			http.NotFound(w, r)
			return
		}
		serveMaterialBatch(w, r, receiver, servesEveryDigest)
	}))
	t.Cleanup(server.Close)
	transport := server.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.InsecureSkipVerify = true
	transport.TLSClientConfig.VerifyConnection = func(tls.ConnectionState) error { return nil }
	t.Cleanup(transport.CloseIdleConnections)
	return server.URL, &http.Client{Transport: transport}
}

// GWKS-453: a fourth member that has joined but not yet received every
// material file answers the batch read with 404. The other members counted
// that as a definitive "no", failed their whole proof and closed business
// for minutes. A member without the copy only withholds its vote; the
// others still form the majority, and wrong bytes still fail the proof.
func TestAMemberWithoutTheMaterialCopyWithholdsItsVote(t *testing.T) {
	body := []byte("material bytes every older member holds")
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	items := []materialBatchItem{{Digest: digest, Bytes: int64(len(body))}}

	newcomerURL, newcomerClient := materialVotePeer(t, 4, nil)
	err := verifyCandidateRemoteMaterialItems(t.Context(), newcomerClient, newcomerURL, items, 4)
	if !errors.Is(err, errMaterialPeerUnanswered) || peerUnansweredReasonOf(err) != string(peerHoldsNoCopy) {
		t.Fatalf("newcomer's batch answer = %v, want no verdict because it holds no copy", err)
	}
	if voted, voteErr := materialPeerVote(err); voted || voteErr != nil {
		t.Fatalf("a member without the copy decided the proof: voted=%t err=%v", voted, voteErr)
	}

	// The large-file read answers 404 with the receiver's own body
	// (material_transport_http.go) for the same reason; a member of another
	// release that does not serve the route answers with the router's 404.
	// Both are no verdict, told apart for the log.
	for _, tc := range []struct {
		name   string
		answer func(http.ResponseWriter, *http.Request)
		reason peerUnansweredReason
	}{
		{"holds no copy", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, materialReplicaAbsentBody, http.StatusNotFound)
		}, peerHoldsNoCopy},
		{"serves no route", http.NotFound, peerServesNoRoute},
	} {
		single := httptest.NewTLSServer(http.HandlerFunc(tc.answer))
		transport := single.Client().Transport.(*http.Transport).Clone()
		transport.TLSClientConfig.InsecureSkipVerify = true
		transport.TLSClientConfig.VerifyConnection = func(tls.ConnectionState) error { return nil }
		err = verifyRemoteMaterialReplica(t.Context(), &http.Client{Transport: transport}, single.URL, digest, int64(len(body)), 4)
		transport.CloseIdleConnections()
		single.Close()
		if got := peerUnansweredReasonOf(err); got != string(tc.reason) {
			t.Fatalf("single-file read, %s: %v (reason %q), want %q", tc.name, err, got, tc.reason)
		}
		if voted, voteErr := materialPeerVote(err); voted || voteErr != nil {
			t.Fatalf("single-file read, %s, decided the proof: voted=%t err=%v", tc.name, voted, voteErr)
		}
	}
	// The batch route missing on a peer of another release.
	routeless := httptest.NewTLSServer(http.NotFoundHandler())
	defer routeless.Close()
	routelessTransport := routeless.Client().Transport.(*http.Transport).Clone()
	routelessTransport.TLSClientConfig.InsecureSkipVerify = true
	routelessTransport.TLSClientConfig.VerifyConnection = func(tls.ConnectionState) error { return nil }
	defer routelessTransport.CloseIdleConnections()
	err = verifyCandidateRemoteMaterialItems(t.Context(), &http.Client{Transport: routelessTransport}, routeless.URL, items, 6)
	if peerUnansweredReasonOf(err) != string(peerServesNoRoute) {
		t.Fatalf("batch route missing: %v", err)
	}
	if voted, voteErr := materialPeerVote(err); voted || voteErr != nil {
		t.Fatalf("a peer without the batch route decided the proof: voted=%t err=%v", voted, voteErr)
	}

	// Four members: this one and three peers, of which the newcomer is one.
	// Two copies on peers are required; the two older peers supply them.
	holderA, clientA := materialVotePeer(t, 2, map[string][]byte{digest: body})
	holderB, clientB := materialVotePeer(t, 3, map[string][]byte{digest: body})
	peers := []struct {
		url    string
		client *http.Client
		id     uint64
	}{{newcomerURL, newcomerClient, 4}, {holderA, clientA, 2}, {holderB, clientB, 3}}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	quorum := runCandidatePeerQuorum(ctx, len(peers), 2, len(peers), func(workCtx context.Context, index int) (bool, error) {
		peer := peers[index]
		return materialPeerVote(verifyCandidateRemoteMaterialItems(workCtx, peer.client, peer.url, items, peer.id))
	})
	if quorum != nil {
		t.Fatalf("two older members hold the copy, but the proof failed: %v", quorum)
	}

	// Only the newcomer and one holder: no majority, which is no answer, not a refusal.
	quorum = runCandidatePeerQuorum(ctx, 2, 2, 2, func(workCtx context.Context, index int) (bool, error) {
		peer := peers[index]
		return materialPeerVote(verifyCandidateRemoteMaterialItems(workCtx, peer.client, peer.url, items, peer.id))
	})
	if !errors.Is(quorum, errCandidateMaterialNoMajority) || !proofClusterLost(quorum) {
		t.Fatalf("one copy of two required = %v, want no majority (no answer)", quorum)
	}

	// A peer that holds different bytes under the digest still fails the proof.
	wrong := append([]byte(nil), body...)
	wrong[0] ^= 0xff
	liarURL, liarClient := materialVotePeer(t, 5, map[string][]byte{digest: wrong})
	err = verifyCandidateRemoteMaterialItems(t.Context(), liarClient, liarURL, items, 5)
	if voted, voteErr := materialPeerVote(err); voted || voteErr == nil {
		t.Fatalf("different bytes stopped failing the proof: voted=%t err=%v (%v)", voted, voteErr, err)
	}
}
