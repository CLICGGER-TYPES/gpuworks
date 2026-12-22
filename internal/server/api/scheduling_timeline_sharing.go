package api

import (
	"context"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

// The stats of the deployments that share GPUs, as the fleet's sharing stats
// and a node page's timeline answer them (docs/reference/api.md, section
// 驻留时间线), are SchedulingActivity's. The fleet's are each deployment's own
// wherever it ran (SharingStats); a node page's count only its instances on
// the named nodes: the awake and present time from the segments the page's
// lanes are derived from (store.SegmentCoverage), the yields and wakes from
// the activity's counts of those nodes (DeploymentsOnNodes), given to
// SharingRows. The answer's scope says which.

// sharingWindows are the windows of the fleet's sharing stats, in the order
// the UI offers them; sharingDefault is the one when none is asked for.
var (
	sharingWindows = []timelineWindow{
		{"15m", 15 * time.Minute}, {"1h", time.Hour}, {"6h", 6 * time.Hour}, {"24h", 24 * time.Hour},
	}
	sharingDefault = sharingWindows[2]
)

// timelineWindow is a window a timeline answers for.
type timelineWindow struct {
	key  string
	span time.Duration
}

// option is the window as the answer lists it.
func (w timelineWindow) option() dto.TimelineWindowOption {
	return dto.TimelineWindowOption{Key: w.key, Seconds: int64(w.span / time.Second)}
}

// wire is the window ending at now as the answer names it.
func (w timelineWindow) wire(now time.Time) dto.TimelineWindow {
	return dto.TimelineWindow{From: now.Add(-w.span), To: now, Hours: int(w.span / time.Hour), Key: w.key, Seconds: int64(w.span / time.Second)}
}

func timelineOptions(windows []timelineWindow) []dto.TimelineWindowOption {
	out := make([]dto.TimelineWindowOption, len(windows))
	for i, w := range windows {
		out[i] = w.option()
	}
	return out
}

// sharingTimeline is the answer of the fleet's sharing stats over the window
// win ending at until, with no node's lanes: what the scheduling center
// shows beside the overview.
func sharingTimeline(rows []dto.TimelineDeployment, win timelineWindow, until time.Time) dto.SchedulingTimeline {
	return dto.SchedulingTimeline{
		Scope: dto.TimelineScopeFleet, Window: win.wire(until), Windows: timelineOptions(sharingWindows),
		Nodes: []dto.TimelineNode{}, Deployments: rows,
	}
}

// seriesQuery reads a metric's series over a range (Unix ms) at a step, those
// whose labels hold every matcher.
type seriesQuery = func(ctx context.Context, metric string, matchers map[string]string, startMS, endMS, stepMS int64) ([]dto.MonitorSeries, error)

// heldSeries is how the sharing stats read the gateway's series of the
// requests it held; nil on a server that keeps no series.
func (a *apiHandlers) heldSeries() seriesQuery {
	if a.d.MetricsQuery == nil {
		return nil
	}
	return func(ctx context.Context, metric string, matchers map[string]string, startMS, endMS, stepMS int64) ([]dto.MonitorSeries, error) {
		answer, err := a.d.MetricsQuery(ctx, metric, matchers, startMS, endMS, stepMS)
		return answer.Series, err
	}
}

// roundedSeconds is a length in ms as whole seconds, 0 when not positive.
func roundedSeconds(ms int64) int64 {
	if ms <= 0 {
		return 0
	}
	return (ms + 500) / 1000
}
