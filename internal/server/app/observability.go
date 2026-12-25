package app

import (
	"context"
	"errors"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/logstore"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/obsfan"
	"gpuworks.ai/gpuworks/internal/server/obsingest"
	"gpuworks.ai/gpuworks/internal/server/obsreplica"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
	"gpuworks.ai/gpuworks/internal/server/uxstore"
)

// observability is the server's metrics, log and request stores and their
// ingestion (obsingest), with the reads the API, the automation and the AI
// assistant make of them in the shapes they take. Every read of them goes
// through fan, which on a control-plane cluster asks every member for its
// part (ADR 0120 decision 4.2); the stores themselves are only written here.
type observability struct {
	*obsingest.Pipeline
	fan      *obsfan.Reader
	replicas *obsreplica.Pool
	guard    *obsreplica.Guard
}

// openObservability opens the metrics.db, logs.db and ux.db under the data
// dir. Its reads cover this member alone until reachMembers.
func openObservability(dataDir string) (*observability, error) {
	p, err := obsingest.Open(dataDir)
	if err != nil {
		return nil, err
	}
	return newObservabilityWithReplicas(p, obsreplica.NewPool(dataDir)), nil
}

// newObservability reads p's stores, this member's alone until
// reachMembers.
func newObservability(p *obsingest.Pipeline) *observability {
	return newObservabilityWithReplicas(p, nil)
}

func newObservabilityWithReplicas(p *obsingest.Pipeline, replicas *obsreplica.Pool) *observability {
	return &observability{
		Pipeline: p,
		replicas: replicas,
		fan:      &obsfan.Reader{Logs: p.Logs(), Metrics: p.TSDB(), Requests: p.UX(), Replicas: replicas},
	}
}

// Close stops any subordinate headroom guard worker, closes any cached local
// shadow-replica handles, and closes the primary stores.
func (o *observability) Close() {
	if o == nil {
		return
	}
	if o.guard != nil {
		o.guard.Stop()
	}
	if o.replicas != nil {
		_ = o.replicas.Close()
	}
	if o.Pipeline != nil {
		o.Pipeline.Close()
	}
}

// proxyMetricsSink adapts an Accountant flush batch to the metrics ingest
// path, the same one every agent-reported metric batch already goes through.
// It always runs on the Accountant's own single writer goroutine (see
// proxy.Accountant), never on a request-handling goroutine.
func proxyMetricsSink(obs *observability) func([]tsdb.Sample) {
	return func(samples []tsdb.Sample) {
		batch := make([]proto.MetricSample, 0, len(samples))
		for _, s := range samples {
			batch = append(batch, proto.MetricSample{Metric: s.Metric, Labels: s.Labels, Value: s.Value, TimeMS: s.TimeMS})
		}
		obs.IngestMetrics("server", batch)
	}
}

// queryMetrics answers a range query as wire series: one per label set, each
// point a [unix ms, value] pair, from every member's samples.
func (o *observability) queryMetrics(ctx context.Context, metric string, matchers map[string]string, startMS, endMS, stepMS int64) (api.MetricsAnswer, error) {
	res, err := o.fan.QueryRange(ctx, metric, matchers, startMS, endMS, stepMS)
	if err != nil {
		return api.MetricsAnswer{}, err
	}
	out := make([]dto.MonitorSeries, 0, len(res.Series))
	for _, s := range res.Series {
		points := make([]dto.Point, 0, len(s.Points))
		for _, p := range s.Points {
			points = append(points, dto.Point{float64(p.TimeMS), p.Value})
		}
		labels := s.Labels
		if labels == nil {
			labels = map[string]string{}
		}
		out = append(out, dto.MonitorSeries{Labels: labels, Points: points})
	}
	return api.MetricsAnswer{Series: out, Coverage: coverageDTO(res.Coverage)}, nil
}

// coverageDTO is which members a read covers, on the wire.
func coverageDTO(c memberdata.Coverage) dto.Coverage {
	return dto.Coverage{Partial: c.Partial, UnavailableMembers: c.Unavailable}
}

// hostMemory reads a node's host memory from the members' newest samples
// by planning.RecentHostMemory, the reader an operator's L1 sleep uses too.
func (o *observability) hostMemory() planning.HostMemory {
	return o.hostMemoryContext(context.Background())
}

// hostMemoryContext is hostMemory bound to ctx so background term workers
// cancel peer metric fan-out promptly when their term or generation ends.
func (o *observability) hostMemoryContext(ctx context.Context) planning.HostMemory {
	return planning.RecentHostMemory(func(metric, node string, sinceMS int64) (float64, bool) {
		res, err := o.fan.LatestMetrics(ctx, metric, map[string]string{"node": node}, sinceMS)
		if err != nil || len(res.Points) == 0 {
			return 0, false
		}
		return res.Points[0].Value, true
	}, time.Now)
}

// latestMetrics is each series' newest sample across the members. Its
// callers read the last two minutes for a current value, and a value they
// do not find reads as not known (a dash, a quota pending as unknown, no
// host memory), never as zero: a member that does not answer leaves out
// only the newest samples it holds, which the answer does not name.
func (o *observability) latestMetrics(metric string, matchers map[string]string, sinceMS int64, asOfMS ...int64) ([]api.MetricLatest, error) {
	res, err := o.fan.LatestMetrics(context.Background(), metric, matchers, sinceMS, asOfMS...)
	if err != nil {
		return nil, err
	}
	out := make([]api.MetricLatest, 0, len(res.Points))
	for _, point := range res.Points {
		out = append(out, api.MetricLatest{Labels: point.Labels, Value: point.Value, TimeMS: point.TimeMS})
	}
	return out, nil
}

// logEntryDTO converts a line into the api wire shape.
func logEntryDTO(e obsfan.Entry) api.LogEntry {
	return api.LogEntry{
		ID: e.ID, Instance: e.Instance, Node: e.Node, Level: e.Level,
		Source: e.Source, TimeMS: e.TimeMS, Line: e.Line, Member: e.Member,
	}
}

func logsFilterOf(f api.LogsFilter) logstore.Filter {
	return logstore.Filter{
		Query: f.Query, Instance: f.Instance, Instances: f.Instances, Node: f.Node, Level: f.Level,
		Source: f.Source, FromMS: f.FromMS, ToMS: f.ToMS,
		CursorTS: f.CursorTS, CursorID: f.CursorID,
		Limit: f.Limit, WithTotal: f.WithTotal,
	}
}

func (o *observability) searchLogs(ctx context.Context, f api.LogsFilter) (api.LogsPage, error) {
	res, err := o.fan.SearchLogs(ctx, logsFilterOf(f), f.Cursor)
	if errors.Is(err, obsfan.ErrCursorInvalid) {
		return api.LogsPage{}, api.ErrLogsCursorInvalid
	}
	if err != nil {
		return api.LogsPage{}, err
	}
	page := api.LogsPage{Total: res.Total, TotalCapped: res.TotalCapped, Truncated: res.More, Cursor: res.Cursor,
		Coverage: coverageDTO(res.Coverage), Items: make([]api.LogEntry, 0, len(res.Entries))}
	for _, e := range res.Entries {
		page.Items = append(page.Items, logEntryDTO(e))
	}
	return page, nil
}

func (o *observability) contextLogs(ctx context.Context, a api.LogsAnchor) (api.LogsWindow, error) {
	res, err := o.fan.ContextLogs(ctx, a.Member, obsfan.LogAnchor{Instance: a.Instance, Node: a.Node, TS: a.TS, ID: a.ID, Before: a.Before, After: a.After})
	if err != nil {
		return api.LogsWindow{}, err
	}
	window := api.LogsWindow{Items: make([]api.LogEntry, 0, len(res.Entries)), MatchIndex: res.MatchIndex, Coverage: coverageDTO(res.Coverage)}
	for _, e := range res.Entries {
		window.Items = append(window.Items, logEntryDTO(e))
	}
	return window, nil
}

func (o *observability) histogramLogs(ctx context.Context, f api.LogsFilter, bucketMS int64) (api.LogsBuckets, error) {
	filter := logsFilterOf(f)
	filter.CursorTS, filter.CursorID, filter.Limit, filter.WithTotal = 0, 0, 0, false
	res, err := o.fan.HistogramLogs(ctx, filter, bucketMS)
	if err != nil {
		return api.LogsBuckets{}, err
	}
	items := make([]api.LogsBucket, 0, len(res.Buckets))
	for _, b := range res.Buckets {
		items = append(items, api.LogsBucket{StartMS: b.StartMS, Counts: b.Counts})
	}
	return api.LogsBuckets{List: dto.NewList(items), Coverage: coverageDTO(res.Coverage)}, nil
}

// agentRejectDTOs answers the hub's recent handshake refusals on the wire.
func agentRejectDTOs(events []hub.RejectEvent) []dto.AgentReject {
	out := make([]dto.AgentReject, 0, len(events))
	for _, e := range events {
		out = append(out, dto.AgentReject{TokenPrefix: e.TokenPrefix, Reason: e.Reason, Remote: e.Remote, At: e.At})
	}
	return out
}

// opsstats.Observability implementation on *observability.

func (o *observability) HasRequestLog() bool { return o != nil && o.UX() != nil }

func (o *observability) SetRequestLogLimits(maxAge time.Duration, maxBytes int64) {
	if o != nil && o.UX() != nil {
		o.UX().SetLimits(maxAge, maxBytes)
	}
}

func (o *observability) RetainMetrics(ctx context.Context, cutoffMS int64) error {
	return o.TSDB().Retain(ctx, cutoffMS)
}

func (o *observability) RetainLogs(ctx context.Context, cutoffMS int64) error {
	return o.Logs().Retain(ctx, cutoffMS)
}

func (o *observability) RetainReplicas(ctx context.Context, policy obsreplica.RetentionPolicy) error {
	if o.replicas == nil {
		return nil
	}
	return o.replicas.Retain(ctx, policy)
}

func (o *observability) RequestDays() ([]uxstore.RequestDay, error) {
	return o.UX().RequestDays()
}

func (o *observability) ScanRequestDay(ctx context.Context, day string, beforeMS int64, fn func(uxrecord.Request) error) error {
	return o.UX().ScanDay(ctx, day, beforeMS, fn)
}
