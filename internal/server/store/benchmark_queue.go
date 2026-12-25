package store

import (
	"encoding/json"
	"fmt"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/benchqueue"
)

// BenchmarkConflictPolicy is what a create does when the new run conflicts
// with a run not yet finished (ADR 0124 decision 2). It is not stored: the
// run's state, or its BENCHMARK_CONFLICT_OVERRIDDEN warning, says which one
// was chosen.
type BenchmarkConflictPolicy string

const (
	// BenchmarkConflictRefuse creates nothing and returns the conflict.
	BenchmarkConflictRefuse BenchmarkConflictPolicy = "refuse"
	// BenchmarkConflictQueue creates the run queued.
	BenchmarkConflictQueue BenchmarkConflictPolicy = "queue"
	// BenchmarkConflictStart creates the run pending anyway and records the
	// override on it.
	BenchmarkConflictStart BenchmarkConflictPolicy = "start"
)

// Valid reports whether p is one of the three policies.
func (p BenchmarkConflictPolicy) Valid() bool {
	return p == BenchmarkConflictRefuse || p == BenchmarkConflictQueue || p == BenchmarkConflictStart
}

// BenchmarkConflictError is a refused create: where the run would have
// queued and the runs that hold it back.
type BenchmarkConflictError struct {
	// Standing names the blockers of the new run's tenant only: a blocker
	// that is another tenant's run has RunID 0 and no RunName (ADR 0099
	// decision 6).
	Standing benchqueue.Standing
	// Conflicts counts every open run the new one conflicts with, of every
	// tenant; the blockers name only the oldest of each kind.
	Conflicts int
}

// SameOrigin reports whether the oldest run holding the new one back
// generates load from the same place.
func (e *BenchmarkConflictError) SameOrigin() bool {
	return e.Standing.Blockers[0].Kind == benchqueue.KindLoadOrigin
}

func (e *BenchmarkConflictError) Error() string {
	first := e.Standing.Blockers[0]
	if first.RunID == 0 {
		return fmt.Sprintf("benchmark conflicts with a run of another tenant (%s)", first.Kind)
	}
	return fmt.Sprintf("benchmark conflicts with run %d (%s)", first.RunID, first.Kind)
}

// benchmarkCreateAttempts bounds how often a create whose writer was busy is
// run again before the busy answer is returned.
const benchmarkCreateAttempts = 3

// admitNewBenchmarkRun sets the state a new run takes, in the create's
// transaction. The open runs it weighs the run against are every tenant's
// (ADR 0099 decision 6); a refusal names only those of the run's tenant.
func admitNewBenchmarkRun(tx *gorm.DB, run *BenchmarkRun, policy BenchmarkConflictPolicy) error {
	open, err := openBenchmarkRuns(tx)
	if err != nil {
		return err
	}
	self, err := resolveBenchmarkTargetNodes(tx, []BenchmarkRun{*run})
	if err != nil {
		return err
	}
	candidate := self[0].QueueRun()
	standing := benchqueue.Evaluate(queueRuns(open)).Place(candidate)
	now := time.Now().UTC()
	run.CreatedAt = now
	switch {
	case standing.Admit:
		run.State, run.AdmittedAt = "pending", &now
	case policy == BenchmarkConflictRefuse:
		conflicts := 0
		for _, other := range open {
			if benchqueue.Conflict(candidate, other.QueueRun()) != "" {
				conflicts++
			}
		}
		standing.Blockers = blockersSeenBy(standing.Blockers, tenantsOf(open), run.TenantID)
		return &BenchmarkConflictError{Standing: standing, Conflicts: conflicts}
	case policy == BenchmarkConflictQueue:
		run.State = "queued"
	default:
		run.State, run.AdmittedAt = "pending", &now
		run.Warnings = string(mustJSON(appendWarning(run.Warnings, proto.BenchmarkWarningConflictOverridden)))
	}
	return nil
}

// appendWarning adds code to a run's warnings document unless it is there.
func appendWarning(raw, code string) []string {
	var warnings []string
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &warnings)
	}
	for _, w := range warnings {
		if w == code {
			return warnings
		}
	}
	return append(warnings, code)
}

// CountQueuedBenchmarkRuns counts the queued runs of every tenant over the
// state index: the admission loop's check that there is anything to do.
func (s *Store) CountQueuedBenchmarkRuns() (int64, error) {
	var n int64
	return n, queuedBenchmarkRunsQuery(s.reader()).Count(&n).Error
}

// queuedBenchmarkRunsQuery is the queued runs of every tenant, over the
// state index: what an admission round with nothing queued reads, and all
// it reads.
func queuedBenchmarkRunsQuery(db *gorm.DB) *gorm.DB {
	return acrossTenants(db).db.Model(&BenchmarkRun{}).Where("state = ?", "queued")
}

// BenchmarkAdmission is one queued run the admission loop found admissible,
// with the target snapshot it took for it and the warnings to add (ADR 0124
// decision 5).
type BenchmarkAdmission struct {
	RunID          uint
	TargetSnapshot string
	Warnings       []string
	// InstanceUUID, when set, replaces the instance a gateway run names to
	// describe its deployment: the one it named is gone, this one serves now.
	InstanceUUID string
}

// BenchmarkTargetGone is a queued run whose target no longer exists.
type BenchmarkTargetGone struct {
	RunID uint
	// What is deployment, instance or node; ID names it.
	What string
	ID   string
}

// BenchmarkAdmissionRound is what one round of the admission loop asks the
// store to write.
type BenchmarkAdmissionRound struct {
	// Now is the admitting server's clock: the admission time, and the
	// reference for the wait limit.
	Now     time.Time
	MaxWait time.Duration
	Admit   []BenchmarkAdmission
	Gone    []BenchmarkTargetGone
	// CredentialExpired are queued runs whose stored gateway credential the
	// gateway would refuse (ADR 0124, 2026-12-04 amendment).
	CredentialExpired []BenchmarkCredentialExpired
}

// BenchmarkCredentialExpired is a queued run whose stored gateway credential
// the gateway would refuse, and why: one of the reasons benchexec names.
type BenchmarkCredentialExpired struct {
	RunID  uint
	Reason string
}

// BenchmarkAdmissionOutcome is what a round changed.
type BenchmarkAdmissionOutcome struct {
	// Admitted are the runs now pending, with the load origin that will
	// execute them.
	Admitted []ActiveBenchmarkRun
	Expired  []uint
	Failed   []uint
}

// AdmitBenchmarkRuns writes one admission round in one write transaction
// (ADR 0124 decision 4): queued runs past the wait limit end canceled,
// queued runs whose target is gone or whose gateway credential no longer
// authenticates end failed, and each candidate still
// admissible under the rule, re-applied here to what the transaction reads,
// moves to pending with its snapshot. Every change is conditional on the run
// still being queued, so two loops writing one database admit a run once. A
// candidate no longer admissible stays queued; its snapshot is dropped. The
// queue is every tenant's runs (ADR 0099 decision 6).
func (s *Store) AdmitBenchmarkRuns(round BenchmarkAdmissionRound) (BenchmarkAdmissionOutcome, error) {
	var out BenchmarkAdmissionOutcome
	var tenants map[uint]TenantID
	now := round.Now.UTC()
	err := s.db.Transaction(func(tx *gorm.DB) error {
		out = BenchmarkAdmissionOutcome{}
		open, err := openBenchmarkRuns(tx)
		if err != nil {
			return err
		}
		// A run that ends below was queued, so it is among the open ones.
		tenants = tenantsOf(open)
		for _, run := range open {
			if run.State != "queued" || run.CreatedAt.After(now.Add(-round.MaxWait)) {
				continue
			}
			waited := int64(now.Sub(run.CreatedAt) / time.Second)
			ended, err := endQueuedBenchmarkRun(tx, run.ID, "canceled", now, BenchmarkErrorQueueExpired, map[string]any{"waited_s": waited})
			if err != nil {
				return err
			}
			if ended {
				out.Expired = append(out.Expired, run.ID)
			}
		}
		for _, gone := range round.Gone {
			ended, err := endQueuedBenchmarkRun(tx, gone.RunID, "failed", now, BenchmarkErrorTargetGone, map[string]any{"what": gone.What, "id": gone.ID})
			if err != nil {
				return err
			}
			if ended {
				out.Failed = append(out.Failed, gone.RunID)
			}
		}
		for _, lapsed := range round.CredentialExpired {
			ended, err := endQueuedBenchmarkRun(tx, lapsed.RunID, "failed", now, BenchmarkErrorCredentialExpired, map[string]any{"reason": lapsed.Reason})
			if err != nil {
				return err
			}
			if ended {
				out.Failed = append(out.Failed, lapsed.RunID)
			}
		}
		if len(round.Admit) == 0 {
			return nil
		}
		if len(out.Expired)+len(out.Failed) > 0 {
			if open, err = openBenchmarkRuns(tx); err != nil {
				return err
			}
		}
		queue := benchqueue.Evaluate(queueRuns(open))
		byID := make(map[uint]ActiveBenchmarkRun, len(open))
		for _, run := range open {
			byID[run.ID] = run
		}
		for _, admission := range round.Admit {
			standing, ok := queue.Standing(admission.RunID)
			if !ok || !standing.Admit {
				continue
			}
			updates := map[string]any{"state": "pending", "admitted_at": now, "target_snapshot": admission.TargetSnapshot, "updated_at": now}
			if admission.InstanceUUID != "" {
				updates["instance_uuid"] = admission.InstanceUUID
			}
			result := acrossTenants(tx).db.Model(&BenchmarkRun{}).Where("id = ? AND state = ?", admission.RunID, "queued").Updates(updates)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 0 {
				continue
			}
			if err := mergeBenchmarkWarnings(tx, admission.RunID, admission.Warnings); err != nil {
				return err
			}
			run := byID[admission.RunID]
			run.State = "pending"
			out.Admitted = append(out.Admitted, run)
		}
		return nil
	})
	if err != nil {
		return BenchmarkAdmissionOutcome{}, err
	}
	for _, run := range out.Admitted {
		s.publishOwned(run.TenantID, "benchmark", fmt.Sprint(run.ID), "admitted")
	}
	for _, id := range append(append([]uint(nil), out.Expired...), out.Failed...) {
		s.publishOwned(tenants[id], "benchmark", fmt.Sprint(id), "status")
	}
	return out, nil
}

// endQueuedBenchmarkRun ends a run that is still queued with code and its
// params, stored as the run's progress document like an executor's report.
func endQueuedBenchmarkRun(tx *gorm.DB, id uint, state string, now time.Time, code string, params map[string]any) (bool, error) {
	updates := map[string]any{
		"state": state, "error": code, "ended_at": now, "updated_at": now,
		"progress": string(mustJSON(proto.BenchmarkStatus{ID: id, State: state, StopReason: benchmarkTerminationReason(state), Code: code, Params: params})),
	}
	if state == "failed" {
		updates["verdict"] = string(mustJSON(BenchmarkVerdict{Kind: "failed"}))
	}
	result := acrossTenants(tx).db.Model(&BenchmarkRun{}).Where("id = ? AND state = ?", id, "queued").Updates(updates)
	return result.RowsAffected > 0, result.Error
}
