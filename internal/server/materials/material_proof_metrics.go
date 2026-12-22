//go:build linux && dqlite

package materials

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// CandidateProofStage counts attempted operations. VerifiedBytes counts only
// bytes whose digest and length were accepted; failed reads still contribute
// to Calls and Duration. Durations are cumulative and may overlap Total if a
// measured operation calls another measured operation.
type CandidateProofStage struct {
	Calls         int64
	VerifiedBytes int64
	Duration      time.Duration
}

// CandidateProofMetrics contains aggregate measurements for one on-demand
// candidate proof. It deliberately contains no member IDs, paths or digests.
type CandidateProofMetrics struct {
	FailureStage string
	FailureClass string
	Total        CandidateProofStage
	Enrollment   CandidateProofStage
	// DigestAdmission is the digest cache's admission read before the
	// proof: the publications' database read and the read of each
	// manifest's canonical copy (ADR 0109 decision 10, amendment of
	// 2026-12-12). It reads no trust-root material content.
	DigestAdmission CandidateProofStage
	MembershipGrant CandidateProofStage
	PointerCheck    CandidateProofStage
	LocalHash       CandidateProofStage
	RemoteProbe     CandidateProofStage
	RemoteBatch     CandidateProofStage
	InstalledPaths  CandidateProofStage
}

// VerifyCandidateReceivedManifestBytes retains a fixed diagnostic while
// preserving the receiver verifier's exact manifest and error. fetchErr is
// why this proof could not fetch the manifest it lacked, if it could not; a
// failure keeps the verifier's error and wraps the fetch's outcome too, so
// a fetch with no verdict leaves the proof unanswered (ADR 0148 decision 8).
// The recorded cause names the pointer's source: the proof's first record of
// the step is the one kept, and a join that waits says whose material it
// waits for.
func VerifyCandidateReceivedManifestBytes(ctx context.Context, st materialmodel.Repo, receiver *Receiver, expected materialmodel.ClusterIdentity, pointer materialmodel.MaterialManifestRecord, fetchErr error) (Manifest, error) {
	manifest, err := VerifyReceivedManifestBytes(ctx, st, receiver, expected, pointer)
	if err != nil && fetchErr != nil {
		err = fmt.Errorf("%w (fetching it from the members that hold it: %w)", err, fetchErr)
	}
	// An earlier-version manifest is the caller's to judge: a proof leaves
	// its source out, which is no failure (ADR 0148 decision 2).
	if err != nil && !errors.Is(err, ErrManifestEarlierVersion) {
		RecordCandidateProofFailure(ctx, ProofStageReceivedManifest, &MaterialOfSource{Source: uint64(pointer.SourceMemberID), Err: err})
	}
	return manifest, err
}

// RecordCandidateProofFailure retains only the first failure's fixed stage and
// bounded error class. The caller remains responsible for the original error.
func RecordCandidateProofFailure(ctx context.Context, stage CandidateProofFailureStage, err error) {
	if err == nil {
		return
	}
	RecordCandidateProofStage(ctx, stage, err)
}

type CandidateProofMetricsKey struct{}

type CandidateProofRecorder struct {
	mu      sync.Mutex
	metrics CandidateProofMetrics
	// cause is the error of the step named by metrics.FailureStage, nil
	// when that step ended "not ready" without one.
	cause error
}

// failure is the step the proof stopped at and its error.
func (recorder *CandidateProofRecorder) failure() (CandidateProofFailureStage, error) {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	return CandidateProofFailureStage(recorder.metrics.FailureStage), recorder.cause
}

func (recorder *CandidateProofRecorder) snapshot() CandidateProofMetrics {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	return recorder.metrics
}

type candidateProofStage uint8

const (
	ProofEnrollment candidateProofStage = iota
	ProofDigestAdmission
	proofMembershipGrant
	ProofPointerCheck
	proofLocalHash
	proofRemoteProbe
	ProofRemoteBatch
	ProofInstalledPaths
)

func CandidateProofStart(ctx context.Context) time.Time {
	if recorder, ok := ctx.Value(CandidateProofMetricsKey{}).(*CandidateProofRecorder); !ok || recorder == nil {
		return time.Time{}
	}
	return time.Now()
}

func CandidateProofObserve(ctx context.Context, stage candidateProofStage, started time.Time, verifiedBytes int64) {
	if started.IsZero() {
		return
	}
	recorder, ok := ctx.Value(CandidateProofMetricsKey{}).(*CandidateProofRecorder)
	if !ok || recorder == nil {
		return
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	metrics := &recorder.metrics
	var target *CandidateProofStage
	switch stage {
	case ProofEnrollment:
		target = &metrics.Enrollment
	case ProofDigestAdmission:
		target = &metrics.DigestAdmission
	case proofMembershipGrant:
		target = &metrics.MembershipGrant
	case ProofPointerCheck:
		target = &metrics.PointerCheck
	case proofLocalHash:
		target = &metrics.LocalHash
	case proofRemoteProbe:
		target = &metrics.RemoteProbe
	case ProofRemoteBatch:
		target = &metrics.RemoteBatch
	case ProofInstalledPaths:
		target = &metrics.InstalledPaths
	default:
		return
	}
	target.Calls++
	target.VerifiedBytes += verifiedBytes
	target.Duration += time.Since(started)
}

func GrantProofMembership(ctx context.Context, st materialmodel.Repo, expected materialmodel.ClusterIdentity, key string) (uint64, materialmodel.ClusterMembershipGrant, error) {
	started := CandidateProofStart(ctx)
	revision, grant, err := st.GrantClusterMembership(ctx, expected, key)
	CandidateProofObserve(ctx, proofMembershipGrant, started, 0)
	return revision, grant, err
}

// GrantProofMembershipKeys observes one multi-key grant as a single
// membership grant stage: the proof's bracket cost no longer scales with the
// number of published sources.
func GrantProofMembershipKeys(ctx context.Context, st materialmodel.Repo, expected materialmodel.ClusterIdentity, keys []string) (uint64, materialmodel.ClusterMembershipGrant, error) {
	started := CandidateProofStart(ctx)
	revision, grant, err := st.GrantClusterMembershipKeys(ctx, expected, keys)
	CandidateProofObserve(ctx, proofMembershipGrant, started, 0)
	return revision, grant, err
}

// VerifyCandidateRemoteReplica has the holder of a file too large for a
// batch check its own copy, with the HEAD probe replication uses, instead of
// reading the whole file back (ADR 0109 decision 10, amendment of
// 2026-12-12). A HEAD answer has no body: the holder's 404 stands for a copy
// it lacks and for one that differs alike, and either way the holder does not
// vote (ADR 0137 decision 7), as a holder without a copy never did.
func VerifyCandidateRemoteReplica(ctx context.Context, client *http.Client, endpoint, digest string, size int64, memberID uint64) error {
	started := CandidateProofStart(ctx)
	err := ProbeRemoteMaterialReplica(ctx, client, endpoint, digest, size, memberID)
	var status *ReceiverStatus
	if errors.As(err, &status) && status.status == http.StatusNotFound {
		err = &PeerUnanswered{reason: PeerHoldsNoCopy, status: http.StatusNotFound}
	}
	verified := int64(0)
	if err == nil {
		verified = size
	}
	CandidateProofObserve(ctx, proofRemoteProbe, started, verified)
	return err
}
