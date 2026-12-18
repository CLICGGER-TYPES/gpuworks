//go:build linux && dqlite

package app

import (
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

type slowProofRenewal struct {
	tier         string
	budgetMS     int64
	totalMS      int64
	ready        bool
	failureStage string
	stages       dto.MemberProofRenewalStages
	observedAt   time.Time
}

// proofRenewalHealth tracks candidate material-proof renewals that exceeded
// the storage tier's slow-renewal budget S (ADR 0109 decision 10) since
// process start. Its mutex is self-contained and never held across another
// subsystem's lock (ADR 0066).
type proofRenewalHealth struct {
	mu        sync.Mutex
	slowCount uint64
	lastSlow  *slowProofRenewal
}

func proofRenewalStagesFromMetrics(metrics CandidateProofMetrics) dto.MemberProofRenewalStages {
	return dto.MemberProofRenewalStages{
		EnrollmentMS:      metrics.Enrollment.Duration.Milliseconds(),
		DigestAdmissionMS: metrics.DigestAdmission.Duration.Milliseconds(),
		MembershipGrantMS: metrics.MembershipGrant.Duration.Milliseconds(),
		PointerCheckMS:    metrics.PointerCheck.Duration.Milliseconds(),
		LocalHashMS:       metrics.LocalHash.Duration.Milliseconds(),
		InstalledPathsMS:  metrics.InstalledPaths.Duration.Milliseconds(),
		RemoteBatchMS:     metrics.RemoteBatch.Duration.Milliseconds(),
		RemoteProbeMS:     metrics.RemoteProbe.Duration.Milliseconds(),
	}
}

func (h *proofRenewalHealth) recordSlow(observedAt time.Time, tier string, budget time.Duration, ready bool, metrics CandidateProofMetrics) uint64 {
	if h == nil {
		return 1
	}
	if observedAt.IsZero() {
		observedAt = time.Now()
	}
	stages := proofRenewalStagesFromMetrics(metrics)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.slowCount++
	h.lastSlow = &slowProofRenewal{
		tier:         tier,
		budgetMS:     budget.Milliseconds(),
		totalMS:      metrics.Total.Duration.Milliseconds(),
		ready:        ready,
		failureStage: metrics.FailureStage,
		stages:       stages,
		observedAt:   observedAt.UTC(),
	}
	return h.slowCount
}

func (h *proofRenewalHealth) slowCountValue() uint64 {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.slowCount
}

func (h *proofRenewalHealth) snapshot() *dto.MemberProofRenewals {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.slowCount == 0 || h.lastSlow == nil {
		return nil
	}
	last := *h.lastSlow
	return &dto.MemberProofRenewals{
		SlowCount:        h.slowCount,
		Tier:             last.tier,
		SlowRenewalMS:    last.budgetMS,
		LastTotalMS:      last.totalMS,
		LastReady:        last.ready,
		LastFailureStage: last.failureStage,
		LastStages:       last.stages,
		LastObservedAt:   last.observedAt,
	}
}

// currentProofRenewals returns the slow-renewal tracker this App shares with
// the closed member that lent its material service (memberMaterialPointers).
func (a *App) currentProofRenewals() *proofRenewalHealth {
	if a == nil {
		return nil
	}
	if a.lentMaterial.proofRenewals != nil {
		return a.lentMaterial.proofRenewals
	}
	return &a.proofRenewals
}

// proofRenewalsAnswer returns this member's slow proof-renewal summary for
// authenticated /api/v1/healthz; nil when no renewal has exceeded S.
func (a *App) proofRenewalsAnswer() *dto.MemberProofRenewals {
	return a.currentProofRenewals().snapshot()
}
