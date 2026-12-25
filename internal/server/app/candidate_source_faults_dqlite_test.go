//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestNativeCandidateSourceGrantFaultsStayClosed(t *testing.T) {
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	db := f.stores[0].DB().WithContext(ctx)
	var admission store.ClusterAdmission
	if err := db.Where("key_fingerprint = ?", f.keys[1]).First(&admission).Error; err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"negative", "exhausted", "ignored-update", "failed-update"} {
		t.Run(name, func(t *testing.T) {
			switch name {
			case "negative":
				conn, err := f.databases[0].SQL.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				if _, err := conn.ExecContext(ctx, "PRAGMA ignore_check_constraints=ON"); err != nil {
					t.Fatal(err)
				}
				_, updateErr := conn.ExecContext(ctx, "UPDATE cluster_admissions SET material_grant_sequence=-1 WHERE key_fingerprint=?", f.keys[1])
				_, resetErr := conn.ExecContext(ctx, "PRAGMA ignore_check_constraints=OFF")
				if updateErr != nil || resetErr != nil {
					t.Fatalf("install legacy invalid counter: %v / %v", updateErr, resetErr)
				}
			case "exhausted":
				if err := db.Model(&store.ClusterAdmission{}).Where("key_fingerprint = ?", f.keys[1]).UpdateColumn("material_grant_sequence", int64(math.MaxInt64)).Error; err != nil {
					t.Fatal(err)
				}
			default:
				raise := "IGNORE"
				if name == "failed-update" {
					raise = "ABORT, 'injected source grant failure'"
				}
				statement := fmt.Sprintf("CREATE TRIGGER candidate_source_grant_failure BEFORE UPDATE OF material_grant_sequence ON cluster_admissions WHEN NEW.key_fingerprint='%s' BEGIN SELECT RAISE(%s); END", f.keys[1], raise)
				if err := db.Exec(statement).Error; err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() {
				if err := db.Exec("DROP TRIGGER IF EXISTS candidate_source_grant_failure").Error; err != nil {
					t.Error(err)
				}
				if err := db.Model(&store.ClusterAdmission{}).Where("key_fingerprint = ?", f.keys[1]).UpdateColumn("material_grant_sequence", admission.MaterialGrantSequence).Error; err != nil {
					t.Error(err)
				}
			})
			requests := f.requests.Load()
			ready, metrics, err := f.prove(ctx)
			if ready || err != nil || metrics.MembershipGrant.Calls != 1 || f.requests.Load() != requests {
				t.Fatalf("bad source grant authorized/read peers: ready=%t grants=%d remote=%d err=%v", ready, metrics.MembershipGrant.Calls, f.requests.Load()-requests, err)
			}
		})
	}
}

// Mutate actual replicated state or canonical bytes only after both first
// source checks, while authenticated batch requests are in flight. The second
// local checks and the source/final grants must close the proof. A source
// revoked or rekeyed meanwhile is the exception: the holders read the
// publications on every request and refuse its manifest with a coded 403,
// which is no vote (ADR 0148 decision 8), so the proof ends at the remote step
// with no answer, and the next proof, with the change still in place, never
// counts that source.
func TestNativeCandidateProofRejectsChangesDuringRemoteReads(t *testing.T) {
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	db := f.stores[0].DB().WithContext(ctx)
	var admission store.ClusterAdmission
	if err := db.Where("key_fingerprint = ?", f.keys[1]).First(&admission).Error; err != nil {
		t.Fatal(err)
	}
	asset := []byte("tiny agent override")
	digest := materialTestDigest(asset)
	path := filepath.Join(f.receivers[0].Root(), digest[:2], digest)
	for _, name := range []string{"revoked-source", "replaced-key", "changed-origin", "changed-source-id", "changed-pointer-time", "corrupt-bytes", "redirected-index", "failed-final-source-grant"} {
		t.Run(name, func(t *testing.T) {
			var once sync.Once
			result := make(chan error, 1)
			f.mu.Lock()
			f.before = func() {
				once.Do(func() {
					var err error
					switch name {
					case "revoked-source":
						_, err = f.stores[0].RevokeClusterAdmission(ctx, f.expected().ClusterID, f.keys[1])
					case "replaced-key":
						err = db.Model(&store.ClusterAdmission{}).Where("address = ?", admission.Address).UpdateColumn("key_fingerprint", strings.Repeat("f", 64)).Error
					case "changed-origin":
						err = f.stores[0].SetClusterEnrollmentOriginForVerifiedKey(ctx, f.expected(), f.keys[1], "https://127.0.0.1:1")
					case "changed-source-id":
						err = db.Model(&store.MaterialManifestRecord{}).Where("source_member_id = ?", f.pointers[0].SourceMemberID).UpdateColumn("source_member_id", int64(99999)).Error
					case "changed-pointer-time":
						err = db.Model(&store.MaterialManifestRecord{}).Where("source_member_id = ?", f.pointers[0].SourceMemberID).UpdateColumn("recorded_at", time.Now().UTC().Add(time.Hour)).Error
					case "corrupt-bytes":
						err = os.WriteFile(path, []byte("tiny agent overridX"), 0600)
					case "redirected-index":
						err = db.Model(&store.MaterialReplica{}).Where("digest = ? AND member_id = ?", digest, f.receivers[0].MemberID()).UpdateColumn("path", path+".redirected").Error
					case "failed-final-source-grant":
						err = db.Exec(fmt.Sprintf("CREATE TRIGGER candidate_source_grant_failure BEFORE UPDATE OF material_grant_sequence ON cluster_admissions WHEN NEW.key_fingerprint='%s' BEGIN SELECT RAISE(ABORT, 'injected final source grant failure'); END", f.keys[1])).Error
					}
					result <- err
				})
			}
			// The holders' answers to the batch reads, by member.
			var answers sync.Mutex
			var answered []holderAnswer
			if name == "revoked-source" || name == "replaced-key" {
				f.served = func(index int, answer *httptest.ResponseRecorder) {
					answers.Lock()
					defer answers.Unlock()
					answered = append(answered, holderAnswer{member: index, status: answer.Code, refusal: answer.Header().Get(materialManifestRefusalHeader)})
				}
			}
			f.mu.Unlock()
			t.Cleanup(func() {
				f.mu.Lock()
				f.before, f.served = nil, nil
				f.mu.Unlock()
				for _, err := range []error{
					db.Exec("DROP TRIGGER IF EXISTS candidate_source_grant_failure").Error,
					db.Model(&store.ClusterAdmission{}).Where("address = ?", admission.Address).Updates(map[string]any{"key_fingerprint": admission.KeyFingerprint, "revoked_at": nil, "enrollment_origin": admission.EnrollmentOrigin}).Error,
					db.Model(&store.MaterialManifestRecord{}).Where("source_key = ?", f.keys[1]).Updates(map[string]any{"source_member_id": f.pointers[0].SourceMemberID, "recorded_at": f.pointers[0].RecordedAt}).Error,
					os.WriteFile(path, asset, 0600),
					db.Model(&store.MaterialReplica{}).Where("digest = ? AND member_id = ?", digest, f.receivers[0].MemberID()).UpdateColumn("path", path).Error,
				} {
					if err != nil {
						t.Error(err)
					}
				}
			})
			first := &renewalPeers{}
			proof := f.proveRecorded(withRenewalPeers(ctx, first))
			answers.Lock()
			firstAnswers := slices.Clone(answered)
			answers.Unlock()
			select {
			case faultErr := <-result:
				if faultErr != nil {
					t.Fatal(faultErr)
				}
			default:
				t.Fatal("did not reach authenticated remote-read seam")
			}
			if name != "revoked-source" && name != "replaced-key" {
				if proof.ready || proof.err != nil || proof.metrics.MembershipGrant.Calls < 1 || proof.metrics.MembershipGrant.Calls > 2 {
					t.Fatalf("changed proof accepted: %s", proof)
				}
				return
			}
			// No answer at the remote step, before the recheck and the
			// closing grant: a revocation in the middle of the check is the
			// closing grant's question (ADR 0148 decision 8), and the next
			// proof's opening grant answers it.
			if proof.ready || proof.metrics.MembershipGrant.Calls != 1 || !errors.Is(proof.err, context.DeadlineExceeded) || proof.stage != proofStageRemoteQuorum || !errors.Is(proof.cause, errCandidateMaterialNoMajority) {
				t.Fatalf("changed source was not no answer at the remote step: %s", proof)
			}
			// Both peers were asked and neither voted: each holder refused
			// the changed source's manifest with a coded 403.
			firstPeers, noMajority := first.SnapshotState()
			askedPeers := map[uint64]bool{}
			for _, peer := range firstPeers {
				askedPeers[peer.ID()] = true
				if peer.Outcome() == renewalPeerVoted {
					t.Fatalf("a peer voted on the changed source: %+v", firstPeers)
				}
			}
			if !noMajority || len(askedPeers) != 2 || !askedPeers[f.databases[1].ID] || !askedPeers[f.databases[2].ID] {
				t.Fatalf("remote step with the changed source: peers=%+v noMajority=%t", firstPeers, noMajority)
			}
			refused := map[int]bool{}
			for _, answer := range firstAnswers {
				if answer.status != http.StatusForbidden || answer.refusal != messages.ErrorMaterialReadForbidden {
					t.Fatalf("a holder answered the changed source's read with %+v, want 403 %s", firstAnswers, messages.ErrorMaterialReadForbidden)
				}
				refused[answer.member] = true
			}
			if !refused[1] || !refused[2] {
				t.Fatalf("holder answers %+v, want a coded 403 from members 1 and 2", firstAnswers)
			}
			peers := &renewalPeers{}
			before := f.askedCounts()
			next := f.proveRecorded(withRenewalPeers(ctx, peers))
			asked := f.askedSince(before)
			if name == "revoked-source" {
				// The opening grant leaves the revoked key out: the proof
				// asks only the third member and is ready on its vote.
				voter := f.databases[2].ID
				if !next.ready || next.err != nil || next.metrics.MembershipGrant.Calls != 2 || asked[0] != 0 || asked[1] != 0 || asked[2] < 1 {
					t.Fatalf("next proof with the source revoked: %s asked=%v", next, asked)
				}
				if len(peers.Peers()) != 1 || peers.Peers()[0].ID() != voter || peers.Peers()[0].Outcome() != renewalPeerVoted {
					t.Fatalf("next proof with the source revoked asked %+v, want only member %d voting", peers.Peers(), voter)
				}
				return
			}
			// The replaced key no longer matches the source's published
			// pointer, so the proof stops at the pointers and asks no one.
			if next.ready || next.err != nil || next.metrics.MembershipGrant.Calls != 1 || next.stage != proofStagePointers || next.cause == nil || asked != [3]int64{} || len(peers.Peers()) != 0 {
				t.Fatalf("next proof with the key replaced: %s asked=%v peers=%+v", next, asked, peers.Peers())
			}
		})
	}
	ready, _, err := f.prove(ctx)
	if !ready || err != nil {
		t.Fatalf("restored exact bytes/authority did not recover: %t %v", ready, err)
	}
}

// holderAnswer is a holder's answer to a batch read: the member that
// answered, the status and the manifest refusal header.
type holderAnswer struct {
	member  int
	status  int
	refusal string
}

// askedCounts is how many requests each member's endpoint has received.
func (f *candidateGrantFixture) askedCounts() [3]int64 {
	var counts [3]int64
	for i := range counts {
		counts[i] = f.asked[i].Load()
	}
	return counts
}

func (f *candidateGrantFixture) askedSince(before [3]int64) [3]int64 {
	counts := f.askedCounts()
	for i := range counts {
		counts[i] -= before[i]
	}
	return counts
}

func (f *candidateGrantFixture) expected() store.ClusterIdentity {
	info := f.bundles[0].info
	return store.ClusterIdentity{ClusterID: info.ClusterID, CAFingerprint: info.CAFingerprint, Protocol: info.Protocol}
}

func TestNativeCandidateProofRequiresCurrentQuorum(t *testing.T) {
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	for _, db := range f.databases[1:] {
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	bounded, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	ready, _, err := f.prove(bounded)
	if ready || err == nil {
		t.Fatalf("isolated native voter authorized candidate: %t %v", ready, err)
	}
	if f.requests.Load() != 0 {
		t.Fatal("read peers without a fresh quorum grant")
	}
}

func TestNativeCandidateProofRejectsLiveSourceIDRemoval(t *testing.T) {
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	sourceID := f.databases[1].ID
	var once sync.Once
	result := make(chan error, 1)
	f.before = func() { once.Do(func() { result <- f.databases[0].Remove(ctx, sourceID) }) }
	ready, metrics, err := f.prove(ctx)
	select {
	case removeErr := <-result:
		if removeErr != nil {
			t.Fatal(removeErr)
		}
	default:
		t.Fatal("did not reach real remote-read membership transition")
	}
	// Depending on where the removal lands, the proof either declines
	// readiness or reports the shrink as an interrupted proof
	// (DeadlineExceeded). It never reports readiness or another failure.
	if ready || (err != nil && !errors.Is(err, context.DeadlineExceeded)) || metrics.MembershipGrant.Calls < 1 || metrics.MembershipGrant.Calls > 2 {
		t.Fatalf("changed live source ID accepted: ready=%t grants=%d err=%v", ready, metrics.MembershipGrant.Calls, err)
	}
	members, err := f.databases[0].Members(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range members {
		if member.ID == sourceID {
			t.Fatal("fixture did not actually remove live source ID")
		}
	}
}
