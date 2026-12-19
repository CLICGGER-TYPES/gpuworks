package app

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/server/obsreplica"
	"gpuworks.ai/gpuworks/internal/server/replicated"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/schedactivity"
	"gpuworks.ai/gpuworks/internal/server/statsdb"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
)

// opsStats runs the long-term statistics of usage analytics (ADR 0055):
// it hands every finished request, GPU sample and minute of held cards to
// rollup's accumulators, writes their deltas out (token usage to the main
// database every minute, the rest to stats.db every five), rolls finished
// days up, and retains every store by the data retention setting, which it
// applies the moment it changes.
type opsStats struct {
	log   *slog.Logger
	store *store.Store
	// term is store as the leader-only loops (runUsageMaintenance,
	// backfill) use it: the term view (App.termStore).
	term  *store.Store
	stats *statsdb.Store
	obs   *observability
	now   func() time.Time

	requests *rollup.Requests
	// tokens writes the token usage out as this process's metering writer
	// (opsstats_tokens.go).
	tokens   *tokenWriter
	gpus     *rollup.GPUs
	gpuTimes *rollup.GPUTimes
	// sched is the scheduling activity (schedactivity.go).
	sched *schedactivity.Service
	// cardModels names each card's model as the inventory last did, for the
	// GPU rows a flush writes; refreshed with every card-time sample.
	cardModels atomic.Pointer[map[rollup.GPUKey]string]
	// meteringSamples counts this process's metering workers running
	// (opsstats_metering.go): while one runs it takes the minute's sample
	// for both copies of card time, and run does not take one of its own. A
	// count rather than a flag, so a term that ends after the next began
	// does not hand the sample back.
	meteringSamples atomic.Int32
	// minuteKeys holds the key of the last metering minute this process
	// took (opsstats_metering.go).
	minuteKeys meteringMinuteKeys
	// gpuSampleInterval overrides gpuTimeEvery in tests when positive;
	// snapshotGPUTime overrides store.GPUTimeSnapshot in tests when non-nil.
	gpuSampleInterval time.Duration
	snapshotGPUTime   func(context.Context) (store.GPUTimeSnapshot, error)

	// fallback is what the configuration asks for, used when the setting
	// row is broken.
	fallback store.DataRetention
	// retention is the replicated setting; its Group follows it and
	// OnChange applies it (apply).
	retention *replicated.Setting[store.DataRetention]
	// liveSinceMS is when live accumulation began (store.UsageRollupState):
	// what ended before it is only known from the one-off fill.
	liveSinceMS int64
	// kick asks the maintenance loop for a pass now (a setting changed);
	// usageKick asks the leader's token usage retention the same.
	kick, usageKick chan struct{}

	// rolledThrough is the latest day stats.db is known to have rolled
	// up; maintenance passes start after it. Only the loop touches it.
	rolledThrough rollup.Day
	// importMu serializes one-time local stats.db imports between
	// ops_statistics and usage_backfill so quality backfill never races
	// local quality import on upgrade.
	importMu sync.Mutex
	mu       sync.Mutex
	last     opsPasses
	dropped  statsDropTracker
}

// opsPasses are the last maintenance results the status reports.
type opsPasses struct {
	retainAt, rollupAt, flushAt time.Time
	retainErr, rollupErr        string
	flushErr                    string
	// usageRollupErr and usageRetainErr are the last token usage roll-up's
	// and retention's, which only the leader runs (runUsageMaintenance).
	usageRollupErr, usageRetainErr string
	// flushRows and flushMS describe the last usage flush, the one whose
	// size grows with the key x deployment combinations in use.
	flushRows int
	flushMS   int64
	// lateRows counts the usage and card time rows this process's writes
	// moved out of a closed metering hour since it started (ADR 0103
	// decision 2).
	lateRows int64
	// unresolvedWrites and unresolvedSince are this process's token and stats
	// writes of unknown outcome and when the oldest was made (zero when none).
	unresolvedWrites int
	unresolvedSince  time.Time
	// droppedStatsRows counts quality and GPU delta rows dropped when a
	// leadership term ended and the final flush failed (ADR 0120 4.4).
	droppedStatsRows int64
}

const (
	usageFlushEvery   = time.Minute
	statsFlushEvery   = 5 * time.Minute
	gpuTimeEvery      = time.Minute
	maintainEvery     = 10 * time.Minute
	retainEvery       = time.Hour
	rollupGrace       = 5 * time.Minute // a day rolls up once its last flush is in
	opsStatsFlushTime = 30 * time.Second
)

// newOpsStats opens stats.db, seeds the data retention setting from the
// configuration on a first start, records when live accumulation began (at
// since on a first start, or now when since is zero) and hooks the GPU
// samples of every metrics ingest batch.
func newOpsStats(settings *replicated.Group, dataDir string, metricsRetention time.Duration, since time.Time, st, term *store.Store, obs *observability, log *slog.Logger) (*opsStats, error) {
	stats, err := statsdb.Open(filepath.Join(dataDir, "stats.db"))
	if err != nil {
		return nil, err
	}
	o := &opsStats{
		log: log, store: st, term: term, stats: stats, obs: obs, now: time.Now,
		requests: rollup.NewRequests(), tokens: newTokenWriter(st), gpus: rollup.NewGPUs(), gpuTimes: rollup.NewGPUTimes(),
		fallback: store.DefaultDataRetention(metricsRetention, serverTimeZone()),
		kick:     make(chan struct{}, 1), usageKick: make(chan struct{}, 1),
	}
	current, created, err := st.EnsureDataRetention(o.fallback)
	if err != nil {
		stats.Close()
		return nil, err
	}
	if !created && current.MetricsHours != o.fallback.MetricsHours {
		log.Warn("metrics_retention is only the first start's default; the data retention setting decides",
			"setting_hours", current.MetricsHours, "configured_hours", o.fallback.MetricsHours)
	}
	// Every member follows the setting and applies what another member
	// saved (ADR 0120 background); a read that fails keeps the retention in
	// effect rather than the configured default.
	if o.retention, err = replicated.New(settings, st, replicated.Spec[store.DataRetention]{Key: string(store.SettingDataRetention), Fallback: o.fallback,
		Codec: replicated.Codec[store.DataRetention]{Decode: store.DecodeDataRetention(o.fallback), Encode: store.EncodeDataRetention}}); err != nil {
		stats.Close()
		return nil, err
	}
	o.retention.OnChange(o.apply)
	if since.IsZero() {
		since = o.now()
	}
	state, err := st.UsageRollupState(since)
	if err != nil {
		stats.Close()
		return nil, err
	}
	o.liveSinceMS = state.LiveSinceMS
	o.applyRequestLogLimits(current)
	obs.OnSamples(o.observeSamples)
	o.newSchedulingActivity()
	return o, nil
}

// serverTimeZone is the IANA name of the server's zone: TZ, the
// /etc/localtime link, /etc/timezone, or UTC.
func serverTimeZone() string {
	valid := func(name string) bool {
		_, err := time.LoadLocation(name)
		return name != "" && name != "Local" && err == nil
	}
	if tz := strings.TrimPrefix(os.Getenv("TZ"), ":"); valid(tz) {
		return tz
	}
	if target, err := os.Readlink("/etc/localtime"); err == nil {
		if i := strings.Index(target, "zoneinfo/"); i >= 0 && valid(target[i+len("zoneinfo/"):]) {
			return target[i+len("zoneinfo/"):]
		}
	}
	if b, err := os.ReadFile("/etc/timezone"); err == nil && valid(strings.TrimSpace(string(b))) {
		return strings.TrimSpace(string(b))
	}
	if name := time.Local.String(); valid(name) {
		return name
	}
	return "UTC"
}

// Retention is the setting in effect.
func (o *opsStats) Retention() store.DataRetention { return o.retention.Get() }

// SetRetention validates, stores and applies a new setting at once.
func (o *opsStats) SetRetention(r store.DataRetention) error {
	ctx, cancel := context.WithTimeout(context.Background(), opsStatsFlushTime)
	defer cancel()
	return o.retention.Save(ctx, r)
}

// followRetention reads the setting now and applies it when another member
// changed it: the settings page does before it shows the setting.
func (o *opsStats) followRetention() { _ = o.retention.Refresh() }

// apply puts r in effect (the setting's OnChange) and asks for a retention
// pass by it.
func (o *opsStats) apply(r store.DataRetention) {
	o.applyRequestLogLimits(r)
	for _, kick := range o.retentionKicks() {
		select {
		case kick <- struct{}{}:
		default:
		}
	}
}

// retentionKicks are the loops that retain by the setting and run a pass
// when it changes: this member's stats.db maintenance and the leader's token
// usage retention (runUsageMaintenance).
func (o *opsStats) retentionKicks() []chan struct{} { return []chan struct{}{o.kick, o.usageKick} }

func (o *opsStats) applyRequestLogLimits(r store.DataRetention) {
	if o.obs != nil && o.obs.UX() != nil {
		o.obs.UX().SetLimits(time.Duration(r.RequestLogDays)*24*time.Hour, int64(r.RequestLogMaxMB)<<20)
	}
}

func (o *opsStats) location() *time.Location {
	loc, err := o.Retention().Location()
	if err != nil {
		return time.UTC
	}
	return loc
}

// observeRequest takes a finished request from the gateway.
func (o *opsStats) observeRequest(r uxrecord.Request) { o.requests.Observe(r) }

// gpuMetrics are the per-card samples GPU utilization counts.
var gpuMetrics = map[string]rollup.GPUMetric{
	"gpuworks_gpu_utilization":         rollup.GPUUtilization,
	"gpuworks_gpu_memory_used_bytes":   rollup.GPUMemoryUsed,
	"gpuworks_gpu_memory_total_bytes":  rollup.GPUMemoryTotal,
	"gpuworks_gpu_power_watts":         rollup.GPUPower,
	"gpuworks_gpu_temperature_celsius": rollup.GPUTemperature,
}

// observeSamples takes a metrics ingest batch on the ingest goroutine and
// counts its card samples.
func (o *opsStats) observeSamples(batch []tsdb.Sample) {
	if !o.Retention().GPU {
		return
	}
	var cards []rollup.GPUSample
	for _, s := range batch {
		metric, ok := gpuMetrics[s.Metric]
		if !ok || s.Labels["instance"] != "" || s.Labels["node"] == "" {
			continue
		}
		index, ok := atoiOK(s.Labels["gpu"])
		if !ok {
			continue
		}
		cards = append(cards, rollup.GPUSample{
			Key:    rollup.GPUKey{NodeUUID: s.Labels["node"], GPUIndex: index, GPUUUID: s.Labels["gpu_uuid"]},
			Metric: metric, Value: s.Value, TimeMS: s.TimeMS,
		})
	}
	o.gpus.Observe(cards)
}

func atoiOK(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, true
}

func (o *opsStats) gpuSampleEvery() time.Duration {
	if o.gpuSampleInterval > 0 {
		return o.gpuSampleInterval
	}
	return gpuTimeEvery
}

func (o *opsStats) gpuTimeSnapshot(ctx context.Context) (store.GPUTimeSnapshot, error) {
	if o.snapshotGPUTime != nil {
		return o.snapshotGPUTime(ctx)
	}
	return o.store.GPUTimeSnapshot(ctx)
}

// sampleGPUTime counts the cards held over the last interval and refreshes
// the card models the GPU rows are written with.
func (o *opsStats) sampleGPUTime(ctx context.Context, at time.Time, interval time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r := o.Retention()
	if !r.GPUTime && !r.GPU {
		return nil
	}
	snap, err := o.gpuTimeSnapshot(ctx)
	if err != nil {
		return err
	}
	o.sampleAnalytics(at, interval, readHeldCards(snap), r)
	return nil
}

// sampleAnalytics hands one reading of the held cards to the analytics:
// the card models of the GPU rows, and the card time of stats.db when it is
// kept.
func (o *opsStats) sampleAnalytics(at time.Time, interval time.Duration, h heldCards, r store.DataRetention) {
	o.cardModels.Store(&h.models)
	if !r.GPUTime {
		return
	}
	holdings := make([]rollup.Holding, len(h.instances))
	for i, in := range h.instances {
		holdings[i] = rollup.Holding{DeploymentID: in.DeploymentID, Cards: in.Cards}
	}
	o.gpuTimes.Sample(at, interval, holdings, h.cards)
}

// flushStats writes quality and GPU deltas to the replicated database
// (sharing this process's metering_writers row) and analytics card time to
// local stats.db.
func (o *opsStats) flushStats(ctx context.Context) error {
	var firstErr error
	keep := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	keep(o.flushReplicatedStats(ctx, false, false))
	keep(o.flushLocalStats(ctx))
	return firstErr
}

// flushLocalStats writes this member's analytics card time deltas to local
// stats.db.
func (o *opsStats) flushLocalStats(ctx context.Context) error {
	if t, c := o.gpuTimes.Take(); len(t) > 0 || len(c) > 0 {
		if err := o.stats.AddGPUTime(ctx, t, c); err != nil {
			o.gpuTimes.GiveBack(t, c)
			return err
		}
	}
	return nil
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// run is each member's statistics loop: imports legacy local stats.db rows
// once, flushes this member's quality/GPU deltas to the replicated store and
// card time to local stats.db, samples local card time when metering is not
// running here, and maintains local stats.db / metrics.db / logs.db.
// Leader-only scheduling activity, replicated day roll-ups and replicated
// retention run in runUsageMaintenance (usage_rollup).
func (o *opsStats) run(ctx context.Context) {
	if ctx.Err() != nil {
		o.finalFlush()
		return
	}
	importDone := o.importLocalStats(ctx)
	interval := o.gpuSampleEvery()
	statsTick := time.NewTicker(statsFlushEvery)
	gpuTick := time.NewTicker(interval)
	maintainTick := time.NewTicker(maintainEvery)
	defer statsTick.Stop()
	defer gpuTick.Stop()
	defer maintainTick.Stop()
	var lastRetain time.Time
	maintain := func(force bool) {
		if !importDone {
			importDone = o.importLocalStats(ctx)
		}
		o.rollupDays(ctx)
		if force || o.now().Sub(lastRetain) >= retainEvery {
			lastRetain = o.now()
			o.retain(ctx)
		}
	}
	if ctx.Err() != nil {
		o.finalFlush()
		return
	}
	maintain(true)
	for {
		select {
		case <-ctx.Done():
			o.finalFlush()
			return
		case <-statsTick.C:
			if ctx.Err() != nil {
				o.finalFlush()
				return
			}
			if !importDone {
				importDone = o.importLocalStats(ctx)
			}
			if err := o.flushStats(ctx); err != nil {
				o.log.Warn("statistics flush failed; kept for the next one", "err", err)
			}
		case at := <-gpuTick.C:
			if ctx.Err() != nil {
				o.finalFlush()
				return
			}
			if o.meteringSamples.Load() > 0 {
				continue
			}
			if err := o.sampleGPUTime(ctx, at, interval); err != nil {
				if ctx.Err() != nil {
					o.finalFlush()
					return
				}
				o.log.Warn("card time sample failed", "err", err)
			}
		case <-maintainTick.C:
			if ctx.Err() != nil {
				o.finalFlush()
				return
			}
			maintain(false)
		case <-o.kick:
			if ctx.Err() != nil {
				o.finalFlush()
				return
			}
			maintain(true)
		}
	}
}

// finalFlush writes what accumulated when the server stops; replicated stats
// flush before the final token write so that the final token write can also
// resolve any unknown-outcome stats write and mark the writer done.
func (o *opsStats) finalFlush() {
	ctx, cancel := context.WithTimeout(context.Background(), opsStatsFlushTime)
	defer cancel()
	if err := o.flushReplicatedStats(ctx, true, false); err != nil {
		o.log.Warn("final replicated statistics flush failed", "err", err)
	}
	if err := o.flushUsage(ctx, true); err != nil {
		o.log.Warn("final token usage flush failed", "err", err)
	}
	if err := o.flushLocalStats(ctx); err != nil {
		o.log.Warn("final local card time flush failed", "err", err)
	}
}

// rollupDays rolls up every finished day of this member's stats.db still
// within the hour retention that is not rolled yet: yesterday once its last
// hour is flushed, and any day the server was down at the end of. The
// replicated token usage is the leader's (rollupUsageDays).
func (o *opsStats) rollupDays(ctx context.Context) {
	now := o.now()
	err := o.rollupEach(ctx, o.Retention().StatsHourlyDays, &o.rolledThrough, o.rollupStatsDay)
	o.mu.Lock()
	o.last.rollupAt, o.last.rollupErr = now, errText(err)
	o.mu.Unlock()
	if err != nil {
		o.log.Warn("statistics day roll-up failed", "err", err)
	}
}

// rollupEach rolls up each finished day within hourDays after *through with
// day, moving *through over the days rolled up without an error before them.
func (o *opsStats) rollupEach(ctx context.Context, hourDays int, through *rollup.Day, day func(context.Context, rollup.Day, *time.Location, bool) error) error {
	loc := o.location()
	now := o.now()
	oldest := rollup.DayOf(now.AddDate(0, 0, -hourDays), loc)
	today := rollup.DayOf(now, loc)
	if *through >= oldest {
		oldest = through.Next()
	}
	var firstErr error
	for d := oldest; d < today; d = d.Next() {
		_, end := d.Bounds(loc)
		if now.UnixMilli() < end+rollupGrace.Milliseconds() {
			break
		}
		if err := day(ctx, d, loc, false); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if firstErr == nil {
			*through = d
		}
	}
	return firstErr
}

// rollupDay rolls one day up in both stores; force rolls a day again (the
// fill added hours to it).
//
// A day whose first hours are past a store's hour retention is left as it
// is in that store: its hours are partly gone, and rolling it up again would
// replace its day rows with what is left.
func (o *opsStats) rollupDay(ctx context.Context, day rollup.Day, loc *time.Location, force bool) error {
	if err := o.rollupUsageDay(ctx, day, loc, force); err != nil {
		return err
	}
	if err := o.rollupReplicatedStatsDay(ctx, day, loc, force); err != nil {
		return err
	}
	return o.rollupStatsDay(ctx, day, loc, force)
}

// rollupStatsDay rolls up one day of this member's own stats.db (card time).
func (o *opsStats) rollupStatsDay(ctx context.Context, day rollup.Day, loc *time.Location, force bool) error {
	first, _ := day.HoursOf(loc)
	statsKept := first >= o.now().Add(-time.Duration(o.Retention().StatsHourlyDays)*24*time.Hour).UnixMilli()
	if rolled, err := o.stats.RolledDay(ctx, day); err != nil {
		return err
	} else if statsKept && (force || !rolled) {
		if err := o.flushLocalStats(ctx); err != nil {
			return err
		}
		return o.stats.RollupDay(ctx, day, loc)
	}
	return nil
}

// retain applies the data retention setting to this member's own stores;
// the replicated token usage is the leader's (retainUsage).
func (o *opsStats) retain(ctx context.Context) {
	r := o.Retention()
	loc := o.location()
	now := o.now()
	var errs []string
	note := func(what string, err error) {
		if err != nil && ctx.Err() == nil {
			errs = append(errs, what+": "+err.Error())
		}
	}
	_, err := o.stats.Retain(ctx, now.Add(-time.Duration(r.StatsHourlyDays)*24*time.Hour).UnixMilli(),
		rollup.DayOf(now.AddDate(0, 0, -r.StatsDailyDays), loc))
	note("statistics", err)
	if o.obs != nil {
		// Both honour ctx between batches; what a stop cuts short resumes on
		// the next pass.
		metricsCutoff := now.Add(-time.Duration(r.MetricsHours) * time.Hour).UnixMilli()
		logsCutoff := now.Add(-time.Duration(r.LogsHours) * time.Hour).UnixMilli()
		note("metrics", o.obs.TSDB().Retain(ctx, metricsCutoff))
		note("logs", o.obs.Logs().Retain(ctx, logsCutoff))
		if o.obs.replicas != nil {
			note("observability replicas", o.obs.replicas.Retain(ctx, obsreplica.RetentionPolicy{
				MetricsCutoffMS: metricsCutoff,
				LogsCutoffMS:    logsCutoff,
				RequestMaxAge:   time.Duration(r.RequestLogDays) * 24 * time.Hour,
				RequestMaxBytes: int64(r.RequestLogMaxMB) << 20,
			}))
		}
	}
	o.mu.Lock()
	o.last.retainAt, o.last.retainErr = now, strings.Join(errs, "; ")
	o.mu.Unlock()
	if len(errs) > 0 {
		o.log.Warn("data retention pass failed", "errors", strings.Join(errs, "; "))
	}
}

// close closes stats.db once the loop has made its last flush, after one
// more for the requests the gateway finished while it closed.
func (o *opsStats) close() {
	if o == nil || o.stats == nil {
		return
	}
	o.finalFlush()
	if err := o.stats.Close(); err != nil {
		o.log.Warn("stats.db close failed", "err", err)
	}
}
