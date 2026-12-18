//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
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

// verifyCandidateReceivedMaterialManifestBytes retains a fixed diagnostic while
// preserving the receiver verifier's exact manifest and error. fetchErr is
// why this proof could not fetch the manifest it lacked, if it could not; a
// failure keeps the verifier's error and wraps the fetch's outcome too, so
// a fetch with no verdict leaves the proof unanswered (ADR 0148 decision 8).
// The recorded cause names the pointer's source: the proof's first record of
// the step is the one kept, and a join that waits says whose material it
// waits for.
func verifyCandidateReceivedMaterialManifestBytes(ctx context.Context, st *store.Store, receiver *materialReceiver, expected store.ClusterIdentity, pointer store.MaterialManifestRecord, fetchErr error) (materialManifest, error) {
	manifest, err := verifyReceivedMaterialManifestBytes(ctx, st, receiver, expected, pointer)
	if err != nil && fetchErr != nil {
		err = fmt.Errorf("%w (fetching it from the members that hold it: %w)", err, fetchErr)
	}
	// An earlier-version manifest is the caller's to judge: a proof leaves
	// its source out, which is no failure (ADR 0148 decision 2).
	if err != nil && !errors.Is(err, errMaterialManifestEarlierVersion) {
		recordCandidateProofFailure(ctx, proofStageReceivedManifest, &materialOfSource{source: uint64(pointer.SourceMemberID), err: err})
	}
	return manifest, err
}

// recordCandidateProofFailure retains only the first failure's fixed stage and
// bounded error class. The caller remains responsible for the original error.
func recordCandidateProofFailure(ctx context.Context, stage candidateProofFailureStage, err error) {
	if err == nil {
		return
	}
	recordCandidateProofStage(ctx, stage, err)
}

type candidateProofMetricsKey struct{}

type candidateProofRecorder struct {
	mu      sync.Mutex
	metrics CandidateProofMetrics
	// cause is the error of the step named by metrics.FailureStage, nil
	// when that step ended "not ready" without one.
	cause error
}

// failure is the step the proof stopped at and its error.
func (recorder *candidateProofRecorder) failure() (candidateProofFailureStage, error) {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	return candidateProofFailureStage(recorder.metrics.FailureStage), recorder.cause
}

func (recorder *candidateProofRecorder) snapshot() CandidateProofMetrics {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	return recorder.metrics
}

type candidateProofStage uint8

const (
	proofEnrollment candidateProofStage = iota
	proofDigestAdmission
	proofMembershipGrant
	proofPointerCheck
	proofLocalHash
	proofRemoteProbe
	proofRemoteBatch
	proofInstalledPaths
)

func candidateProofStart(ctx context.Context) time.Time {
	if recorder, ok := ctx.Value(candidateProofMetricsKey{}).(*candidateProofRecorder); !ok || recorder == nil {
		return time.Time{}
	}
	return time.Now()
}

func candidateProofObserve(ctx context.Context, stage candidateProofStage, started time.Time, verifiedBytes int64) {
	if started.IsZero() {
		return
	}
	recorder, ok := ctx.Value(candidateProofMetricsKey{}).(*candidateProofRecorder)
	if !ok || recorder == nil {
		return
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	metrics := &recorder.metrics
	var target *CandidateProofStage
	switch stage {
	case proofEnrollment:
		target = &metrics.Enrollment
	case proofDigestAdmission:
		target = &metrics.DigestAdmission
	case proofMembershipGrant:
		target = &metrics.MembershipGrant
	case proofPointerCheck:
		target = &metrics.PointerCheck
	case proofLocalHash:
		target = &metrics.LocalHash
	case proofRemoteProbe:
		target = &metrics.RemoteProbe
	case proofRemoteBatch:
		target = &metrics.RemoteBatch
	case proofInstalledPaths:
		target = &metrics.InstalledPaths
	default:
		return
	}
	target.Calls++
	target.VerifiedBytes += verifiedBytes
	target.Duration += time.Since(started)
}

func grantMaterialProofMembership(ctx context.Context, st *store.Store, expected store.ClusterIdentity, key string) (uint64, []store.ClusterTransportMember, error) {
	started := candidateProofStart(ctx)
	revision, members, err := st.GrantClusterMembership(ctx, expected, key)
	candidateProofObserve(ctx, proofMembershipGrant, started, 0)
	return revision, members, err
}

// grantMaterialProofMembershipKeys observes one multi-key grant as a single
// membership grant stage: the proof's bracket cost no longer scales with the
// number of published sources.
func grantMaterialProofMembershipKeys(ctx context.Context, st *store.Store, expected store.ClusterIdentity, keys []string) (uint64, []store.ClusterTransportMember, error) {
	started := candidateProofStart(ctx)
	revision, members, err := st.GrantClusterMembershipKeys(ctx, expected, keys)
	candidateProofObserve(ctx, proofMembershipGrant, started, 0)
	return revision, members, err
}

// verifyCandidateRemoteReplica has the holder of a file too large for a
// batch check its own copy, with the HEAD probe replication uses, instead of
// reading the whole file back (ADR 0109 decision 10, amendment of
// 2026-12-12). A HEAD answer has no body: the holder's 404 stands for a copy
// it lacks and for one that differs alike, and either way the holder does not
// vote (ADR 0137 decision 7), as a holder without a copy never did.
func verifyCandidateRemoteReplica(ctx context.Context, client *http.Client, endpoint, digest string, size int64, memberID uint64) error {
	started := candidateProofStart(ctx)
	err := probeRemoteMaterialReplica(ctx, client, endpoint, digest, size, memberID)
	var status *materialReceiverStatus
	if errors.As(err, &status) && status.status == http.StatusNotFound {
		err = &materialPeerUnanswered{reason: peerHoldsNoCopy, status: http.StatusNotFound}
	}
	verified := int64(0)
	if err == nil {
		verified = size
	}
	candidateProofObserve(ctx, proofRemoteProbe, started, verified)
	return err
}

func verifyCandidateRemoteBatch(ctx context.Context, client *http.Client, endpoint string, files []materialBatchItem, memberID uint64) error {
	started := candidateProofStart(ctx)
	err := verifyRemoteMaterialBatch(ctx, client, endpoint, files, memberID)
	verified := int64(0)
	if err == nil {
		for _, file := range files {
			verified += file.Bytes
		}
	}
	candidateProofObserve(ctx, proofRemoteBatch, started, verified)
	return err
}
