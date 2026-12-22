package schedactivity

import (
	"context"
	"time"

	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/schedactivity/activitymodel"
)

// replayReach is how far back the replay reads: the span and an hour, so
// that a day's first bucket, aligned back to its quarter hour, is whole.
const replayReach = Span + time.Hour

// recomputeYield pauses briefly between day segments so background history
// recomputation never starves live control-plane writes.
const recomputeYield = 10 * time.Millisecond

// Replay resets and fills the memory from the replicated event log at the
// start of each leadership term (ADR 0120 decision 4.4), clamped to the
// event retention cutoff so hours whose raw events were pruned are never
// overwritten. Events observed meanwhile are counted after it, none twice.
func (s *Service) Replay(now time.Time) (read int, dropped int, err error) {
	return s.ReplayContext(context.Background(), now)
}

// Reset clears the in-memory scheduling tracker and flush cursor so a member
// that stepped down from leadership no longer holds stale state or flushes
// hours belonging to a later leader (ADR 0120 decision 4.4).
func (s *Service) Reset() {
	s.flushMu.Lock()
	s.flushedThrough = 0
	s.flushMu.Unlock()
	s.Tracker.Reset()
}

// ReplayContext is Replay bounded by ctx.
func (s *Service) ReplayContext(ctx context.Context, now time.Time) (read int, dropped int, err error) {
	st := s.writeStore()
	s.Reset()

	through, err := st.LastEventID()
	if err != nil {
		return 0, 0, err
	}
	since := now.Add(-replayReach)
	cutoff, err := st.EventRetentionCutoffHour(ctx, now)
	if err != nil {
		return 0, 0, err
	}
	if !cutoff.IsZero() && cutoff.After(since) {
		since = cutoff
	}
	count := func(evs []activitymodel.ObservedEvent) {
		read += len(evs)
		s.Tracker.Replayed(evs)
	}
	err = st.ReplaySchedulingActivity(activitymodel.ActivityReplay{Since: since, ThroughID: through, Scheduling: count, Residency: count}, now)
	if err != nil {
		// What the replay counted stays; the memory counts from now on.
		dropped = s.Tracker.Ready(since.UnixMilli(), through)
		return read, dropped, err
	}
	return read, s.Tracker.Ready(since.UnixMilli(), through), nil
}

// Hour is one hour of the memory as the replicated store keeps it, the
// deployments' presence and names read from the store; now bounds an hour in
// progress.
func (s *Service) Hour(hourStart int64, now time.Time) (activitymodel.SchedulingHour, error) {
	end := min(hourStart+hourMS, now.UnixMilli())
	out := activitymodel.SchedulingHour{HourMS: hourStart, Reasons: map[string]int64{}}
	counts := [][]int64{make([]int64, reasonCount)}
	s.Tracker.AddReasons(hourStart, hourStart+hourMS, hourStart, hourMS, counts)
	for i, r := range activitymodel.ActivityReasons() {
		if counts[0][i] > 0 {
			out.Reasons[string(r)] = counts[0][i]
		}
	}
	cards := map[activitymodel.EventCard]int64{}
	s.Tracker.AddCards(hourStart, hourStart+hourMS, cards)
	for c, n := range cards {
		out.Cards = append(out.Cards, activitymodel.SchedulingCard{NodeUUID: c.NodeUUID, GPU: c.GPU, Switches: n})
	}
	from, to := time.UnixMilli(hourStart).UTC(), time.UnixMilli(end).UTC()
	deps := s.Tracker.Deployments(from, to, nil)
	ids := make([]uint, 0, len(deps))
	for id := range deps {
		ids = append(ids, id)
	}
	infos, err := s.writeStore().ResidencyDeployments(ids)
	if err != nil {
		return out, err
	}
	for id, d := range deps {
		info, ok := infos[id]
		if !ok || !activitymodel.ListedInSharing(info, d.ResidencySwitches) {
			continue
		}
		start, stop := activitymodel.Presence(info, d.HeldFrom, d.HeldTo, from, to)
		out.Deployments = append(out.Deployments, activitymodel.SchedulingDeployment{
			DeploymentID: id, AwakeSeconds: roundSeconds(d.AwakeMS), PresentSeconds: roundSeconds(stop.Sub(start).Milliseconds()),
			Yielded: int64(d.Yielded), YieldedTo: int64(d.YieldedTo), Wakes: int64(d.Wakes),
		})
	}
	return out, nil
}

// roundSeconds is a length in ms as whole seconds, 0 when it is not positive.
func roundSeconds(ms int64) int64 {
	if ms <= 0 {
		return 0
	}
	return (ms + 500) / 1000
}

// Flush writes every hour the memory holds whole that is over and not
// written yet, in one transaction; final also writes the hour in progress
// (the term or server stops), which the next leader's term-start replay
// counts again and rewrites. Nothing is written before the replay is in.
func (s *Service) Flush(ctx context.Context, final bool) error {
	if !s.hasStored() || !s.Tracker.IsReady() {
		return nil
	}
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	now := s.Now()
	current := floorTo(now.UnixMilli(), hourMS)
	first := max(s.flushedThrough, ceilTo(s.Tracker.StartMS(), hourMS))
	end := current
	if final {
		end = current + hourMS
	}
	var hours []activitymodel.SchedulingHour
	for h := first; h < end; h += hourMS {
		hour, err := s.Hour(h, now)
		if err != nil {
			return err
		}
		hours = append(hours, hour)
	}
	st := s.writeStore()
	if err := st.ReplaceSchedulingHours(ctx, hours); err != nil {
		return err
	}
	if len(hours) > 0 {
		// Once an hour: stop following instances deleted without a removal
		// event, then drop what has aged out.
		readAt := s.Now()
		live, err := st.InstanceUUIDs()
		if err != nil {
			return err
		}
		s.Tracker.Forget(live, readAt, now)
		s.Tracker.Prune(now)
	}
	s.flushedThrough = max(s.flushedThrough, current)
	return nil
}

// RecomputeHistory performs the one-time background day-by-day recomputation
// of scheduling activity from retained instance events after upgrading from
// local stats.db (ADR 0120 "存量与混跑"). Each day runs in its own temporary
// Tracker (bounded memory) and commits one idempotent ReplaceSchedulingHours
// transaction; if leadership ends mid-way, the next leader restarts cleanly.
func (s *Service) RecomputeHistory(ctx context.Context, loc *time.Location) error {
	if !s.hasStored() {
		return nil
	}
	if loc == nil {
		loc = time.UTC
	}
	st := s.writeStore()
	state, err := st.StatsRollupState(ctx)
	if err != nil || state.SchedRecomputeDone {
		return err
	}
	now := s.Now()
	endMS := floorTo(now.UnixMilli(), hourMS)
	oldest, hasEvents, err := st.OldestEventTime()
	if err != nil {
		return err
	}
	if !hasEvents {
		return st.MarkSchedRecomputeDone(ctx)
	}
	cutoff, err := st.EventRetentionCutoffHour(ctx, now)
	if err != nil {
		return err
	}
	stopMS := floorTo(oldest.UnixMilli(), hourMS)
	if !cutoff.IsZero() && cutoff.UnixMilli() > stopMS {
		stopMS = cutoff.UnixMilli()
	}
	r := s.Retention()
	dailyFloor := now.AddDate(0, 0, -r.StatsDailyDays).UTC().Truncate(time.Hour).UnixMilli()
	if dailyFloor > stopMS {
		stopMS = dailyFloor
	}
	if stopMS >= endMS {
		return st.MarkSchedRecomputeDone(ctx)
	}

	s.recomputingBefore.Store(endMS)
	defer s.recomputingBefore.Store(0)

	today := rollup.DayOf(now, loc)
	todayFrom, _ := today.HoursOf(loc)
	if segStart := max(stopMS, todayFrom); segStart < endMS {
		if err := s.recomputeSegment(ctx, st, segStart, endMS, 0, loc); err != nil {
			return err
		}
		s.recomputingBefore.Store(segStart)
	}
	stopDay := rollup.DayOf(time.UnixMilli(stopMS), loc)
	for d := prevDay(today, loc); d >= stopDay; d = prevDay(d, loc) {
		if err := ctx.Err(); err != nil {
			return err
		}
		dayFrom, dayTo := d.HoursOf(loc)
		segStart := max(stopMS, dayFrom)
		segEnd := min(endMS, dayTo)
		if segStart >= segEnd {
			continue
		}
		if err := s.recomputeSegment(ctx, st, segStart, segEnd, d, loc); err != nil {
			return err
		}
		s.recomputingBefore.Store(segStart)
		if segStart > stopMS {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(recomputeYield):
			}
		}
	}
	return st.MarkSchedRecomputeDone(ctx)
}

func prevDay(d rollup.Day, loc *time.Location) rollup.Day {
	start, _ := d.Bounds(loc)
	return rollup.DayOf(time.UnixMilli(start-1), loc)
}

func (s *Service) recomputeSegment(ctx context.Context, st Store, segStart, segEnd int64, finishedDay rollup.Day, loc *time.Location) error {
	endTime := time.UnixMilli(segEnd).UTC()
	through, err := st.LastEventIDBefore(endTime)
	if err != nil {
		return err
	}
	seg := &Service{
		Tracker: NewTracker(), Store: st, WriteStore: st,
		Now: func() time.Time { return endTime },
	}
	if through > 0 {
		since := time.UnixMilli(segStart).UTC()
		count := func(evs []activitymodel.ObservedEvent) { seg.Tracker.Replayed(evs) }
		if err := st.ReplaySchedulingActivity(activitymodel.ActivityReplay{
			Since: since, Until: endTime, ThroughID: through, Scheduling: count, Residency: count,
		}, endTime); err != nil {
			return err
		}
	}
	seg.Tracker.Ready(segStart, through)

	hours := make([]activitymodel.SchedulingHour, 0, int((segEnd-segStart)/hourMS))
	for h := segStart; h < segEnd; h += hourMS {
		hour, err := seg.Hour(h, endTime)
		if err != nil {
			return err
		}
		hours = append(hours, hour)
	}
	if err := st.ReplaceSchedulingHours(ctx, hours); err != nil {
		return err
	}
	if finishedDay != 0 {
		if err := st.RollupSchedulingDay(ctx, finishedDay, loc); err != nil {
			return err
		}
	}
	return nil
}
