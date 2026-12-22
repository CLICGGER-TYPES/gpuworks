//go:build linux && dqlite

package app

import (
	"context"
	"sync"
	"sync/atomic"

	"gpuworks.ai/gpuworks/internal/server/materials"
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
	materialEligibility       *materials.Eligibility
	materialEligibilityCancel context.CancelFunc
	materialEligibilityDone   chan struct{}
	materialEligibilityClosed bool

	materials materials.Service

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

type memberMaterialPointers = materials.MemberPointers

func (a *App) materialPointers() memberMaterialPointers {
	return a.materials.Pointers()
}

func (a *App) currentMaterialCompletion() *materials.Completion {
	return a.materials.CurrentCompletion()
}
