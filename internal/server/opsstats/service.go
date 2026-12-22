package opsstats

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/server/replicated"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/statsdb"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
)

const (
	usageFlushEvery   = time.Minute
	statsFlushEvery   = 5 * time.Minute
	gpuTimeEvery      = time.Minute
	maintainEvery     = 10 * time.Minute
	retainEvery       = time.Hour
	rollupGrace       = 5 * time.Minute // a day rolls up once its last flush is in
	opsStatsFlushTime = 30 * time.Second
)

// Config configures an opsstats.Service.
type Config struct {
	Settings         *replicated.Group
	DataDir          string
	MetricsRetention time.Duration
	Since            time.Time
	// Member is the member-scoped store adapter.
	Member Store
	// Term is the leader-term-scoped store adapter for leader-only loops.
	Term TermStore
	// Tokens writes this process's metering_writers flushes on the member
	// store. When nil, Member is checked for TokenStore.
	Tokens TokenStore
	// Obs is the member-local observability pipeline.
	Obs Observability
	// TermFinalWrite returns the bounded timeout for term-end flushes; when
	// nil, opsStatsFlushTime is used.
	TermFinalWrite func() time.Duration
	Log            *slog.Logger
}

// Service runs the long-term statistics of usage analytics (ADR 0055):
// it hands every finished request, GPU sample and minute of held cards to
// rollup's accumulators, writes their deltas out (token usage to the main
// database every minute, the rest to stats.db every five), rolls finished
// days up, and retains every store by the data retention setting, which it
// applies the moment it changes.
type Service struct {
	log   *slog.Logger
	store Store
	// term is store as the leader-only loops (RunUsageMaintenance, Backfill,
	// RunMetering) use it: the term view (App.termStore).
	term           TermStore
	stats          *statsdb.Store
	obs            Observability
	termFinalWrite func() time.Duration
	now            func() time.Time

	requests *rollup.Requests
	// tokens writes the token usage out as this process's metering writer.
	tokens   *tokenWriter
	gpus     *rollup.GPUs
	gpuTimes *rollup.GPUTimes
	// sched is the scheduling activity service.
	sched SchedulingActivity
	// cardModels names each card's model as the inventory last did, for the
	// GPU rows a flush writes; refreshed with every card-time sample.
	cardModels atomic.Pointer[map[rollup.GPUKey]string]
	// meteringSamples counts this process's metering workers running: while
	// one runs it takes the minute's sample for both copies of card time, and
	// Run does not take one of its own. A count rather than a flag, so a term
	// that ends after the next began does not hand the sample back.
	meteringSamples atomic.Int32
	// minuteKeys holds the key of the last metering minute this process took.
	minuteKeys meteringMinuteKeys
	// gpuSampleInterval overrides gpuTimeEvery in tests when positive;
	// snapshotGPUTime overrides store.GPUTimeSnapshot in tests when non-nil.
	gpuSampleInterval time.Duration
	snapshotGPUTime   func(context.Context) (GPUTimeSnapshot, error)

	// fallback is what the configuration asks for, used when the setting
	// row is broken.
	fallback Retention
	// retention is the replicated setting; its Group follows it and
	// OnChange applies it (apply).
	retention *replicated.Setting[Retention]
	// liveSinceMS is when live accumulation began (UsageRollupState):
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
	last     Passes
	dropped  statsDropTracker
}

// New opens stats.db, seeds the data retention setting from the configuration
// on a first start, records when live accumulation began (at cfg.Since on a
// first start, or now when zero) and hooks the GPU samples of every metrics
// ingest batch.
func New(cfg Config) (*Service, error) {
	if cfg.Member == nil {
		return nil, errors.New("opsstats: member store is required")
	}
	tokens := cfg.Tokens
	if tokens == nil {
		if ts, ok := cfg.Member.(TokenStore); ok {
			tokens = ts
		}
	}
	if tokens == nil {
		return nil, errors.New("opsstats: token store is required")
	}
	term := cfg.Term
	if term == nil {
		if ts, ok := cfg.Member.(TermStore); ok {
			term = ts
		}
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	stats, err := statsdb.Open(filepath.Join(cfg.DataDir, "stats.db"))
	if err != nil {
		return nil, err
	}
	s := &Service{
		log: log, store: cfg.Member, term: term, stats: stats, obs: cfg.Obs,
		termFinalWrite: cfg.TermFinalWrite, now: time.Now,
		requests: rollup.NewRequests(), tokens: newTokenWriter(tokens), gpus: rollup.NewGPUs(), gpuTimes: rollup.NewGPUTimes(),
		fallback: cfg.Member.DefaultDataRetention(cfg.MetricsRetention, ServerTimeZone()),
		kick:     make(chan struct{}, 1), usageKick: make(chan struct{}, 1),
	}
	current, created, err := cfg.Member.EnsureDataRetention(s.fallback)
	if err != nil {
		stats.Close()
		return nil, err
	}
	if !created && current.MetricsHours != s.fallback.MetricsHours {
		log.Warn("metrics_retention is only the first start's default; the data retention setting decides",
			"setting_hours", current.MetricsHours, "configured_hours", s.fallback.MetricsHours)
	}
	// Every member follows the setting and applies what another member
	// saved (ADR 0120 background); a read that fails keeps the retention in
	// effect rather than the configured default.
	if s.retention, err = replicated.New(cfg.Settings, cfg.Member, replicated.Spec[Retention]{
		Key:      cfg.Member.DataRetentionSettingKey(),
		Fallback: s.fallback,
		Codec: replicated.Codec[Retention]{
			Decode: cfg.Member.DecodeDataRetention(s.fallback),
			Encode: cfg.Member.EncodeDataRetention,
		},
	}); err != nil {
		stats.Close()
		return nil, err
	}
	s.retention.OnChange(s.apply)
	since := cfg.Since
	if since.IsZero() {
		since = s.now()
	}
	state, err := cfg.Member.UsageRollupState(since)
	if err != nil {
		stats.Close()
		return nil, err
	}
	s.liveSinceMS = state.LiveSinceMS
	s.applyRequestLogLimits(current)
	if cfg.Obs != nil {
		cfg.Obs.OnSamples(s.ObserveSamples)
	}
	return s, nil
}

// NewStatsOnly wraps an open statsdb.Store without background stores or
// writers, for tests that only exercise local stats.db replication hooks.
func NewStatsOnly(stats *statsdb.Store) *Service {
	return &Service{stats: stats}
}

// ServerTimeZone is the IANA name of the server's zone: TZ, the
// /etc/localtime link, /etc/timezone, or UTC.
func ServerTimeZone() string {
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

// SetScheduling attaches the scheduling activity service driven by
// RunUsageMaintenance.
func (s *Service) SetScheduling(sched SchedulingActivity) { s.sched = sched }

// Stats returns this member's local stats.db handle.
func (s *Service) Stats() *statsdb.Store {
	if s == nil {
		return nil
	}
	return s.stats
}

// Retention is the setting in effect.
func (s *Service) Retention() Retention { return s.retention.Get() }

// FallbackTimeZone is the server time zone captured as the default retention
// fallback.
func (s *Service) FallbackTimeZone() string { return s.fallback.TimeZone }

// LiveSinceMS is when live accumulation began (UsageRollupState).
func (s *Service) LiveSinceMS() int64 { return s.liveSinceMS }

// Now returns the service's current time.
func (s *Service) Now() time.Time { return s.now() }

// Passes returns a snapshot of the last maintenance pass results.
func (s *Service) Passes() Passes {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

// SetRetention validates, stores and applies a new setting at once.
func (s *Service) SetRetention(r Retention) error {
	ctx, cancel := context.WithTimeout(context.Background(), opsStatsFlushTime)
	defer cancel()
	return s.retention.Save(ctx, r)
}

// FollowRetention reads the setting now and applies it when another member
// changed it: the settings page does before it shows the setting.
func (s *Service) FollowRetention() { _ = s.retention.Refresh() }

// apply puts r in effect (the setting's OnChange) and asks for a retention
// pass by it.
func (s *Service) apply(r Retention) {
	s.applyRequestLogLimits(r)
	for _, kick := range s.retentionKicks() {
		select {
		case kick <- struct{}{}:
		default:
		}
	}
}

func (s *Service) retentionKicks() []chan struct{} { return []chan struct{}{s.kick, s.usageKick} }

func (s *Service) applyRequestLogLimits(r Retention) {
	if s.obs != nil && s.obs.HasRequestLog() {
		s.obs.SetRequestLogLimits(time.Duration(r.RequestLogDays)*24*time.Hour, int64(r.RequestLogMaxMB)<<20)
	}
}

// Location returns the time zone in effect for day roll-ups.
func (s *Service) Location() *time.Location {
	loc, err := s.Retention().Location()
	if err != nil {
		return time.UTC
	}
	return loc
}

// ObserveRequest takes a finished request from the gateway.
func (s *Service) ObserveRequest(r uxrecord.Request) { s.requests.Observe(r) }

// gpuMetrics are the per-card samples GPU utilization counts.
var gpuMetrics = map[string]rollup.GPUMetric{
	"gpuworks_gpu_utilization":         rollup.GPUUtilization,
	"gpuworks_gpu_memory_used_bytes":   rollup.GPUMemoryUsed,
	"gpuworks_gpu_memory_total_bytes":  rollup.GPUMemoryTotal,
	"gpuworks_gpu_power_watts":         rollup.GPUPower,
	"gpuworks_gpu_temperature_celsius": rollup.GPUTemperature,
}

// ObserveSamples takes a metrics ingest batch on the ingest goroutine and
// counts its card samples.
func (s *Service) ObserveSamples(batch []tsdb.Sample) {
	if !s.Retention().GPU {
		return
	}
	var cards []rollup.GPUSample
	for _, sample := range batch {
		metric, ok := gpuMetrics[sample.Metric]
		if !ok || sample.Labels["instance"] != "" || sample.Labels["node"] == "" {
			continue
		}
		index, ok := atoiOK(sample.Labels["gpu"])
		if !ok {
			continue
		}
		cards = append(cards, rollup.GPUSample{
			Key:    rollup.GPUKey{NodeUUID: sample.Labels["node"], GPUIndex: index, GPUUUID: sample.Labels["gpu_uuid"]},
			Metric: metric, Value: sample.Value, TimeMS: sample.TimeMS,
		})
	}
	s.gpus.Observe(cards)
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

func (s *Service) gpuSampleEvery() time.Duration {
	if s.gpuSampleInterval > 0 {
		return s.gpuSampleInterval
	}
	return gpuTimeEvery
}

func (s *Service) gpuTimeSnapshot(ctx context.Context) (GPUTimeSnapshot, error) {
	if s.snapshotGPUTime != nil {
		return s.snapshotGPUTime(ctx)
	}
	return s.store.GPUTimeSnapshot(ctx)
}

// SampleGPUTime counts the cards held over the last interval and refreshes
// the card models the GPU rows are written with.
func (s *Service) SampleGPUTime(ctx context.Context, at time.Time, interval time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r := s.Retention()
	if !r.GPUTime && !r.GPU {
		return nil
	}
	snap, err := s.gpuTimeSnapshot(ctx)
	if err != nil {
		return err
	}
	s.sampleAnalytics(at, interval, ReadHeldCards(snap), r)
	return nil
}

// sampleAnalytics hands one reading of the held cards to the analytics:
// the card models of the GPU rows, and the card time of stats.db when it is
// kept.
func (s *Service) sampleAnalytics(at time.Time, interval time.Duration, h HeldCards, r Retention) {
	s.cardModels.Store(&h.Models)
	if !r.GPUTime {
		return
	}
	holdings := make([]rollup.Holding, len(h.Instances))
	for i, in := range h.Instances {
		holdings[i] = rollup.Holding{DeploymentID: in.DeploymentID, Cards: in.Cards}
	}
	s.gpuTimes.Sample(at, interval, holdings, h.Cards)
}

// FlushStats writes quality and GPU deltas to the replicated database
// (sharing this process's metering_writers row) and analytics card time to
// local stats.db.
func (s *Service) FlushStats(ctx context.Context) error {
	var firstErr error
	keep := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	keep(s.FlushReplicatedStats(ctx, false, false))
	keep(s.FlushLocalStats(ctx))
	return firstErr
}

// FlushLocalStats writes this member's analytics card time deltas to local
// stats.db.
func (s *Service) FlushLocalStats(ctx context.Context) error {
	if t, c := s.gpuTimes.Take(); len(t) > 0 || len(c) > 0 {
		if err := s.stats.AddGPUTime(ctx, t, c); err != nil {
			s.gpuTimes.GiveBack(t, c)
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
