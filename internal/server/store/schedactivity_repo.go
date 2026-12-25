package store

import (
	"context"
	"time"

	"gpuworks.ai/gpuworks/internal/server/opsstats/opsmodel"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/schedactivity/activitymodel"
)

// SchedActivity projects DataRetention to the narrow activitymodel.Retention view.
func (r DataRetention) SchedActivity() activitymodel.Retention {
	return activitymodel.Retention{
		StatsHourlyDays: r.StatsHourlyDays,
		StatsDailyDays:  r.StatsDailyDays,
		TimeZone:        r.TimeZone,
	}
}

// SchedActivityRetention is the retention setting the operations statistics
// hold, as the scheduling activity reads it.
func SchedActivityRetention(r opsmodel.Retention) activitymodel.Retention {
	return DataRetentionFromOpsStats(r).SchedActivity()
}

// SchedActivityRepo adapts *Store to activitymodel.Store so schedactivity does
// not import store.
type SchedActivityRepo struct {
	st *Store
}

// SchedActivityRepo returns the scheduling-activity repository backed by s.
func (s *Store) SchedActivityRepo() activitymodel.Store {
	if s == nil {
		return nil
	}
	return &SchedActivityRepo{st: s}
}

func (r *SchedActivityRepo) StatsRollupState(ctx context.Context) (activitymodel.RollupState, error) {
	st, err := r.st.StatsRollupState(ctx)
	if err != nil {
		return activitymodel.RollupState{}, err
	}
	return activitymodel.RollupState{
		SchedMergedBeforeMS: st.SchedMergedBeforeMS,
		SchedRecomputeDone:  st.SchedRecomputeDone,
	}, nil
}

func (r *SchedActivityRepo) SchedulingReasons(ctx context.Context, sr activitymodel.StatsRange) ([]activitymodel.SchedulingReasonRow, error) {
	return r.st.SchedulingReasons(ctx, StatsRange{Daily: sr.Daily, From: sr.From, To: sr.To})
}

func (r *SchedActivityRepo) SchedulingCards(ctx context.Context, sr activitymodel.StatsRange) ([]activitymodel.SchedulingCard, error) {
	return r.st.SchedulingCards(ctx, StatsRange{Daily: sr.Daily, From: sr.From, To: sr.To})
}

func (r *SchedActivityRepo) NodeDisplayNames(uuids []string) (map[string]string, error) {
	names, _, err := r.st.EventNodeRefs(uuids, nil)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(names))
	for uuid, ref := range names {
		out[uuid] = ref.Name
	}
	return out, nil
}

func (r *SchedActivityRepo) LastEventID() (uint, error) {
	return r.st.LastEventID()
}

func (r *SchedActivityRepo) LastEventIDBefore(until time.Time) (uint, error) {
	return r.st.LastEventIDBefore(until)
}

func (r *SchedActivityRepo) OldestEventTime() (time.Time, bool, error) {
	return r.st.OldestEventTime()
}

func (r *SchedActivityRepo) EventRetentionCutoffHour(ctx context.Context, now time.Time) (time.Time, error) {
	return r.st.EventRetentionCutoffHour(ctx, now)
}

func (r *SchedActivityRepo) ReplaySchedulingActivity(rep activitymodel.ActivityReplay, now time.Time) error {
	return r.st.ReplaySchedulingActivity(rep, now)
}

func (r *SchedActivityRepo) ResidencyDeployments(ids []uint) (map[uint]activitymodel.ResidencyDeployment, error) {
	return r.st.ResidencyDeployments(ids)
}

func (r *SchedActivityRepo) SharedDeploymentIDs() ([]uint, error) {
	return r.st.SharedDeploymentIDs()
}

func (r *SchedActivityRepo) LiveCardsOf(deploymentIDs []uint) ([]activitymodel.LiveCards, error) {
	insts, err := r.st.LiveCardsOf(deploymentIDs)
	if err != nil {
		return nil, err
	}
	out := make([]activitymodel.LiveCards, len(insts))
	for i, inst := range insts {
		out[i] = activitymodel.LiveCards{DeploymentID: inst.DeploymentID, NodeID: inst.NodeID, GPUs: inst.GPUs}
	}
	return out, nil
}

func (r *SchedActivityRepo) NodeRefsByID(ids []uint) (map[uint]activitymodel.NodeRef, error) {
	return r.st.NodeRefsByID(ids)
}

func (r *SchedActivityRepo) ReplaceSchedulingHours(ctx context.Context, hours []activitymodel.SchedulingHour) error {
	return r.st.ReplaceSchedulingHours(ctx, hours)
}

func (r *SchedActivityRepo) InstanceUUIDs() (map[string]bool, error) {
	return r.st.InstanceUUIDs()
}

func (r *SchedActivityRepo) MarkSchedRecomputeDone(ctx context.Context) error {
	return r.st.MarkSchedRecomputeDone(ctx)
}

func (r *SchedActivityRepo) RollupSchedulingDay(ctx context.Context, day rollup.Day, loc *time.Location) error {
	return r.st.RollupSchedulingDay(ctx, day, loc)
}
