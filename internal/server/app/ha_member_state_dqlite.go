//go:build linux && dqlite

package app

import (
	"context"
	"sync"
	"sync/atomic"

	"gpuworks.ai/gpuworks/internal/server/materialdigest"
)

// memberState is what an App holds as a member of a replicated control
// plane, beside what every server holds. Its zero value is a single member
// with open business and no enrollment.
type memberState struct {
	// businessHTTP admits requests to the business handler; enrollment is
	// the member's enrollment listener and material endpoint.
	businessHTTP *businessHandlerGate
	enrollment   *enrollmentServer
	// joinedClosed marks a member whose business is closed; legacyClosed one
	// that also waits for a coordinated schema migration. joinedRaft is the
	// Raft session such a member keeps while it has no store.
	joinedClosed bool
	legacyClosed bool
	joinedRaft   joinedRaftSession

	// admissionJournal logs who closed admission and what proofs failed on
	// while it was closed.
	admissionJournal admissionJournal

	materialEligibilityMu     sync.Mutex
	materialEligibility       *materialEligibility
	materialEligibilityCancel context.CancelFunc
	materialEligibilityDone   chan struct{}
	materialEligibilityClosed bool
	// materialPending says for how long replication passes have ended
	// without completing, so that the state is reported once and not on
	// every pass.
	materialPending materialPendingNotice
	// materialReferencesPending says since when full passes have found
	// database references this member has not received (ADR 0095).
	materialReferencesPending materialReferencePendingNotice
	// unmanagedTokenizerRuns says since when full passes have found
	// server-origin benchmark runs whose tokenizer no member keeps.
	unmanagedTokenizerRuns materialReferencePendingNotice
	// materialRowFaults says since when full passes have left out
	// replicated rows for what the row alone says (ADR 0095 decision 12).
	materialRowFaults materialReferencePendingNotice
	// materialWantedGaps says since when derivations have found files
	// the rows name that resolve to no one content.
	materialWantedGaps materialReferencePendingNotice
	// materialConsumerDiffers says since when full passes have found other
	// bytes at material paths than the rows name.
	materialConsumerDiffers materialReferencePendingNotice
	// materialStability remembers what the last self-check saw of the
	// files that differed from this member's publication, so that only
	// stable bytes are a finding (ADR 0148 decision 3).
	materialStability materialScanStability
	// materialUnstable says since when self-checks have found files that
	// keep changing without settling.
	materialUnstable materialReferencePendingNotice
	// materialPeerNotReceived counts consecutive passes in which a peer
	// accepted a pushed manifest yet still refused it as not received, so
	// persistent drop loops are reported with a throttled warning.
	materialPeerNotReceived materialPeerNotReceived
	// materialCompletion is the data-class completion's state: the last
	// wanted set and the copies this process knows are indexed (ADR 0148
	// decision 4).
	materialCompletion materialCompletion
	// materialHolders is the holder-route state of the material receiver
	// the replication loop runs for; nil while none runs.
	materialHolders atomic.Pointer[materialHolders]
	// materialDigests is the digest cache of the long-lived material
	// receiver's data directory, which the proof shares with the holder's
	// HEAD probe (ADR 0109 decision 10, amendment of 2026-12-12); nil while
	// there is none.
	materialDigests atomic.Pointer[materialdigest.Cache]
	// materialReplicas tracks canonical replica repairs and runtime own-replica
	// corruption verdicts for /api/v1/healthz.
	materialReplicas materialReplicaHealth
	// proofRenewals counts material-proof renewals that exceeded this tier's
	// slow-renewal budget S and keeps the latest stage breakdown for /api/v1/healthz.
	proofRenewals proofRenewalHealth
	// lentMaterial is, on a business generation, the closed member's
	// materialHolders and materialDigests, lent read-only (ADR 0066): the
	// generation serves the closed member's material receiver, so it reads
	// whatever holder state and cache the closed member holds now,
	// including after the closed member replaces its enrollment. Zero on
	// every other App.
	lentMaterial memberMaterialPointers
	// batchFilesTakenOver says this process has given every batch file on
	// its disk written before digests were recorded its digest (ADR 0120
	// decision 1, existing rows).
	batchFilesTakenOver atomic.Bool

	// entryCheck observes whether this process may hold the cluster entry.
	// Nil leaves a business-ready member in the candidate set.
	entryCheckMu sync.Mutex
	entryCheck   *entryCheckConfig
	// entryPreflight checks a cluster-entry address. Nil starts as the
	// current user.
	entryPreflightMu sync.Mutex
	entryPreflight   *entryPreflightConfig

	closedBusinessMu sync.Mutex
	closedBusiness   revocableBusiness
	// singleMemberTrust enforces ADR 0148 decision 3 trust-root closure and
	// automatic reopen on a single-member cluster runtime (including a seed
	// freshly restored from backup); nil on standalone servers without
	// enrollment and on closed multi-member runtimes (which use
	// materialEligibility instead).
	singleMemberTrust *singleMemberTrustClosure
	// proofGrace keeps the installed generation through a proof that ran
	// out with no verdict, refusing business and holding its controller
	// stopped meanwhile (closed_business_grace.go). Each generation's
	// runtime borrows it.
	proofGrace proofGrace

	// eventStreams closes open /api/v1/events SSE streams when this member
	// loses leadership or its business generation ends; eventForward points to
	// this generation's forwarder for pre-open leadership checks.
	eventStreams eventStreamLeadership
	eventForward atomic.Pointer[memberForward]
	// leaderWake wakes runLeaderController immediately when memberForward
	// observes leadership loss instead of waiting out the 1s poll interval.
	leaderWake leaderSupervisorWake

	// disaster is set when startup finds a restored data directory that
	// still requires the old member to be isolated.
	disasterMu sync.Mutex
	disaster   *DisasterRecovery
	// inferenceRole remembers the last database leadership observation so a
	// new inference request can see a role change without another lookup.
	inferenceRole inferenceRoleObservation
}

// memberMaterialPointers are a closed member's pointers to the state of its
// material service: the holder-route state (ADR 0148 decision 1) and the
// digest cache (ADR 0109 decision 10, amendment of 2026-12-12). A business
// generation borrows them and never writes them (ADR 0066): its majority
// writes hold their copies, and its healthz reads the cache, of the service
// the closed member runs now, which may be replaced while the generation
// serves.
type memberMaterialPointers struct {
	holders       *atomic.Pointer[materialHolders]
	digests       *atomic.Pointer[materialdigest.Cache]
	completion    *materialCompletion
	stability     *materialScanStability
	replicas      *materialReplicaHealth
	proofRenewals *proofRenewalHealth
}

// materialPointers are a's own pointers, to lend to its generations.
func (a *App) materialPointers() memberMaterialPointers {
	return memberMaterialPointers{
		holders:       &a.materialHolders,
		digests:       &a.materialDigests,
		completion:    &a.materialCompletion,
		stability:     &a.materialStability,
		replicas:      &a.materialReplicas,
		proofRenewals: &a.proofRenewals,
	}
}

// currentMaterialCompletion is the completion state this App shares with the
// closed member that lent its material service (memberMaterialPointers).
func (a *App) currentMaterialCompletion() *materialCompletion {
	if a.lentMaterial.completion != nil {
		return a.lentMaterial.completion
	}
	return &a.materialCompletion
}

// currentMaterialStability is the trust-root scan stability tracker this App
// shares with the closed member that lent its material service.
func (a *App) currentMaterialStability() *materialScanStability {
	if a.lentMaterial.stability != nil {
		return a.lentMaterial.stability
	}
	return &a.materialStability
}
