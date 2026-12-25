//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A proof that no peer gave a verdict in ends without an answer: its callers
// read an expired deadline, so readiness keeps its state until the window
// ends, while the error still says which peer answer it was (ADR 0137
// decision 7). Wrapping it, as the proof's callers do, keeps both.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestAProofNoPeerAnsweredIsTypedAndUnanswered ./internal/server/app
func TestAProofNoPeerAnsweredIsTypedAndUnanswered(t *testing.T) {
	peer := materials.NewPeerUnanswered(peerHoldsNoCopy, 404)
	for name, err := range map[string]error{
		"bare":    materials.NewProofUnansweredError(peer),
		"wrapped": fmt.Errorf("check: %w", materials.NewProofUnansweredError(peer)),
	} {
		t.Run(name, func(t *testing.T) {
			if !errors.Is(err, errMaterialPeerUnanswered) || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("errors.Is: %v", err)
			}
			var got *materialPeerUnanswered
			if !errors.As(err, &got) || got != peer || peerUnansweredReasonOf(err) != string(peerHoldsNoCopy) {
				t.Fatalf("the peer's answer: %v %v", got, err)
			}
			if !store.ProofUnanswered.Unanswered(err) || errors.Is(err, context.Canceled) {
				t.Fatalf("the proof's callers must read no answer: %v", err)
			}
			if got := closedMemberErrorClass(err); got != "deadline_exceeded" {
				t.Fatalf("error class %q", got)
			}
			recorder := &candidateProofRecorder{}
			recordCandidateProofStage(context.WithValue(t.Context(), candidateProofMetricsKey{}, recorder), proofStageRemoteQuorum, err)
			if m := recorder.Snapshot(); m.FailureStage != string(proofStageRemoteQuorum) || m.FailureClass != string(peerHoldsNoCopy) {
				t.Fatalf("diagnostic %q/%q", m.FailureStage, m.FailureClass)
			}
		})
	}
	// A verdict joined to it stays a verdict.
	if store.ProofUnanswered.Unanswered(errors.Join(materials.NewProofUnansweredError(peer), errors.New("digest differs"))) {
		t.Fatal("a joined verdict read as no answer")
	}
}

// The remote step ends as no answer only when every peer that did not vote
// gave no verdict. One unreachable peer among them leaves the old ending,
// and the reason named is the first in the proof's peer order, not the
// first to answer.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestOnlyEveryNonVoterUnansweredEndsTheProofUnanswered ./internal/server/app
func TestOnlyEveryNonVoterUnansweredEndsTheProofUnanswered(t *testing.T) {
	noCopy := materials.NewPeerUnanswered(peerHoldsNoCopy, 404)
	noRoute := materials.NewPeerUnanswered(peerServesNoRoute, 404)
	for _, tc := range []struct {
		name       string
		unanswered []*materialPeerUnanswered
		voted      []bool
		want       *materialPeerUnanswered
	}{
		{"every non-voter holds no copy", []*materialPeerUnanswered{noCopy, noCopy}, []bool{false, false}, noCopy},
		{"one voted, the other holds no copy", []*materialPeerUnanswered{nil, noCopy}, []bool{true, false}, noCopy},
		{"one holds no copy, one unreachable", []*materialPeerUnanswered{noCopy, nil}, []bool{false, false}, nil},
		{"one unreachable, one holds no copy", []*materialPeerUnanswered{nil, noCopy}, []bool{false, false}, nil},
		{"every non-voter unreachable", []*materialPeerUnanswered{nil, nil, nil}, []bool{false, true, false}, nil},
		{"every peer voted", []*materialPeerUnanswered{nil, nil}, []bool{true, true}, nil},
		{"the first in peer order names the reason", []*materialPeerUnanswered{noRoute, noCopy}, []bool{false, false}, noRoute},
		{"no peers", nil, nil, nil},
	} {
		if got := everyNonVoterUnanswered(tc.unanswered, tc.voted); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
