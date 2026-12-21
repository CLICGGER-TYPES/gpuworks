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
	businessHTTP *businessHandlerGate
	enrollment   *enrollmentServer
	joinedClosed bool
	legacyClosed bool
	joinedRaft   joinedRaftSession

	admissionJournal admissionJournal

	materialEligibilityMu     sync.Mutex
	materialEligibility       *materials.Eligibility
	materialEligibilityCancel context.CancelFunc
	materialEligibilityDone   chan struct{}
	materialEligibilityClosed bool

	materials materials.Service

	entryCheckMu     sync.Mutex
	entryCheck       *entryCheckConfig
	entryPreflightMu sync.Mutex
	entryPreflight   *entryPreflightConfig

	closedBusinessMu  sync.Mutex
	closedBusiness    revocableBusiness
	singleMemberTrust *singleMemberTrustClosure
	proofGrace        proofGrace

	eventStreams eventStreamLeadership
	eventForward atomic.Pointer[memberForward]
	leaderWake   leaderSupervisorWake

	disasterMu    sync.Mutex
	disaster      *DisasterRecovery
	inferenceRole inferenceRoleObservation
}

type memberMaterialPointers = materials.MemberPointers

func (a *App) materialPointers() memberMaterialPointers {
	return a.materials.Pointers()
}

func (a *App) currentMaterialCompletion() *materials.Completion {
	return a.materials.CurrentCompletion()
}

func (a *App) currentMaterialStability() *materials.ScanStability {
	return a.materials.CurrentStability()
}
