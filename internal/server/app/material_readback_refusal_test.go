//go:build linux && dqlite

package app

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// A replication pass uploads a new file and reads it back. A receiver that
// could not commit its own grant in time (slow storage) answers that GET with
// a 503 labelled authorization-unavailable: it inspected nothing. The read-back
// must say so, so the pass stays pending and the source keeps serving; only a
// refusal it does not explain, a 403, or another member's bytes is a verdict
// that closes the source (ADR 0095 decision 3, ADR 0109 decision 17). One new
// file is read back with a GET, more with the batch read. Before, the GET
// turned every non-200 answer into "member or length does not match" and the
// batch read dropped the label, so the pass closed the leader for one pass
// (GWKS-873). An authenticated 404 (holds_no_copy or serves_no_route) is also
// no verdict to both the proof and the replication pass: it classifies as
// pending_undecided rather than unclassified, keeping the source open
// (ADR 0137 decision 7, ADR 0095 decision 16, GWKS-873).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestReadBackRefusalWithoutAVerdictKeepsTheSourceOpen$'
func TestReadBackRefusalWithoutAVerdictKeepsTheSourceOpen(t *testing.T) {
	labelled := func(label string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(materialRefusalHeader, label)
			http.Error(w, "material authorization unavailable", http.StatusServiceUnavailable)
		}
	}
	for _, tc := range []struct {
		name             string
		answer           func(http.ResponseWriter, *http.Request)
		closes           bool
		unreachable      bool
		wantOutcome      materialPassOutcome
		unansweredReason peerUnansweredReason
	}{
		{"503 authorization unavailable", labelled(materialRefusalAuthorization), false, true, passPendingUnreachable, ""},
		{"503 receiver not started", labelled(materialRefusalNotStarted), false, true, passPendingUnreachable, ""},
		{"503 verification interrupted", labelled(materialRefusalInterrupted), false, true, passPendingUnreachable, ""},
		{"404 holds no copy", func(w http.ResponseWriter, r *http.Request) {
			body := materialReplicaAbsentBody
			if r.URL.Path == materialBatchPath {
				body = materialBatchAbsentBody
			}
			http.Error(w, body, http.StatusNotFound)
		}, false, false, passPendingUndecided, peerHoldsNoCopy},
		{"404 serves no route", func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}, false, false, passPendingUndecided, peerServesNoRoute},
		{"unlabelled 503", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "not serving", http.StatusServiceUnavailable)
		}, true, false, "", ""},
		{"403 with label", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(materialRefusalHeader, materialRefusalAuthorization)
			http.Error(w, "forbidden", http.StatusForbidden)
		}, true, false, "", ""},
		{"200 naming another member", func(w http.ResponseWriter, _ *http.Request) {
			// The batch read's type and cache headers are right: what
			// differs is the member (and the empty body's length).
			w.Header().Set("Content-Type", materialBatchType)
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Gpuworks-Material-Member", "8")
			w.WriteHeader(http.StatusOK)
		}, true, false, "", ""},
	} {
		for _, files := range []int{1, 2} {
			name := tc.name + map[int]string{1: " single file", 2: " batch"}[files]
			t.Run(name, func(t *testing.T) {
				readBackRefusalCase(t, files, tc.answer, tc.closes, tc.unreachable, tc.wantOutcome, tc.unansweredReason)
			})
		}
	}
}

// readBackRefusalCase sends n new files to a member whose read-back answers
// with answer: one file is read back with a GET, more with the batch read.
func readBackRefusalCase(t *testing.T, n int, answer func(http.ResponseWriter, *http.Request), closes, unreachable bool, wantOutcome materialPassOutcome, unansweredReason peerUnansweredReason) {
	f := newCandidateRemoteSetFixture(t, 7)
	local := map[string]string{}
	var files []MaterialFile
	var items []materialBatchItem
	for i := range n {
		body := []byte(fmt.Sprintf("file %d the receiver does not hold yet", i))
		digest := materialTestDigest(body)
		source := filepath.Join(t.TempDir(), "source")
		if err := os.WriteFile(source, body, 0600); err != nil {
			t.Fatal(err)
		}
		local[digest] = source
		files = append(files, MaterialFile{Class: MaterialOfflineImage, Path: "images/" + digest + ".tar", SHA256: digest})
		items = append(items, materialBatchItem{Digest: digest, Bytes: int64(len(body))})
	}
	uploads, reads := 0, 0
	peer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet, r.Method == http.MethodPost && r.URL.Path == materialBatchPath:
			reads++
			answer(w, r)
			return
		case r.Method == http.MethodHead:
			// The proof's probe of a file too large for a batch.
			answer(w, r)
			return
		case r.Method == http.MethodPost:
			uploads++
		}
		f.handler.ServeHTTP(w, r)
	}))
	peer.TLS = f.server.TLS.Clone()
	peer.StartTLS()
	defer peer.Close()
	// A pass pushes its manifest before the files it lists; the receiver
	// takes only those files from the sender (ADR 0148 decision 1). Only
	// the files the pass sends count as its uploads.
	pushMaterialManifestForTest(t, f.client, peer.URL, f.clusterID, 11, f.senderKey, items, 7)
	uploads = 0

	member := store.ClusterTransportMember{ID: 7, EnrollmentOrigin: peer.URL}
	_, err := replicateMaterialInventoryToPeer(t.Context(), f.store, f.client, member, store.ClusterIdentity{}, f.senderKey, files, local, nil)
	if uploads != n || reads != 1 {
		t.Fatalf("uploads=%d reads=%d, want %d files sent and read back once (err %v)", uploads, reads, n, err)
	}
	if err == nil {
		t.Fatal("the pass succeeded on a read-back that returned no bytes")
	}
	pass := fmt.Errorf("replicate material to member 7: %w", err)
	if got := materialReplicationFailureInvalidates(pass); got != closes {
		t.Fatalf("the pass closes the source: %v, want %v (outcome %q, err %v)", got, closes, materialPassOutcomeOf(pass), err)
	}
	if wantOutcome != "" {
		if got := materialPassOutcomeOf(pass); got != wantOutcome {
			t.Fatalf("materialPassOutcomeOf=%q, want %q (err %v)", got, wantOutcome, err)
		}
	}
	if got := peerUnreachable(err); got != unreachable {
		t.Fatalf("peerUnreachable=%v, want %v (err %v)", got, unreachable, err)
	}
	if unansweredReason != "" {
		if !errors.Is(err, errMaterialPeerUnanswered) || peerUnansweredReasonOf(err) != string(unansweredReason) {
			t.Fatalf("read-back unanswered reason=%q, want %q (err %v)", peerUnansweredReasonOf(err), unansweredReason, err)
		}
	}

	// The proof reads the same way: a refusal without a verdict casts no
	// vote. A file too large for a batch is probed alone with a HEAD, and
	// there anything else fails the vote, except a 404, which is no verdict
	// to the proof: a HEAD answer has no body, so the holder's 404 is no vote
	// whether it lacks the copy or holds one that differs (ADR 0109 decision
	// 10, amendment of 2026-12-12). (The batch read counts any 503 as no
	// answer, so only its refusals without a verdict are asserted.)
	if n == 1 {
		err = verifyCandidateRemoteReplica(t.Context(), f.client, peer.URL, items[0].Digest, items[0].Bytes, 7)
		_, voteErr := materialPeerVote(err)
		if unansweredReason != "" {
			// HEAD carries no body, so every 404 maps to peerHoldsNoCopy.
			if voteErr != nil || !errors.Is(err, errMaterialPeerUnanswered) || peerUnansweredReasonOf(err) != string(peerHoldsNoCopy) {
				t.Fatalf("the proof's vote error %v on a 404, want no vote and a no-answer (err %v)", voteErr, err)
			}
		} else if (voteErr != nil) != closes {
			t.Fatalf("the proof's vote error %v, want a failure=%v (err %v)", voteErr, closes, err)
		}
	} else if !closes {
		err = verifyCandidateRemoteMaterialItems(t.Context(), f.client, peer.URL, items, 7)
		_, voteErr := materialPeerVote(err)
		if unansweredReason != "" {
			if voteErr != nil || !errors.Is(err, errMaterialPeerUnanswered) || peerUnansweredReasonOf(err) != string(unansweredReason) {
				t.Fatalf("the proof's batch read voted %v on a 404, want no vote and reason %q (err %v)", voteErr, unansweredReason, err)
			}
		} else if voteErr != nil || !errors.Is(err, errRemoteMaterialBatchUnavailable) {
			t.Fatalf("the proof's batch read voted %v on a refusal without a verdict (err %v)", voteErr, err)
		}
	}
}
