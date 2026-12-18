//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
)

// observeMaterialGaps updates this member's tracked data-tier gaps after a
// completion pass, logs one structured line whenever a gap appears or clears,
// and emits gpuworks_cluster_material_missing and
// gpuworks_cluster_material_missing_oldest_seconds samples (ADR 0148
// decision 6). Nothing here changes readiness or eligibility.
func (a *App) observeMaterialGaps(ctx context.Context, now time.Time, self uint64, result materialCompletionResult) {
	comp := a.currentMaterialCompletion()
	observations := make([]materialsync.GapObservation, 0, len(result.Missing)+len(result.Wanted.Gaps))
	for _, m := range result.Missing {
		reason := ""
		if m.Err != nil {
			reason = m.Err.Error()
		}
		observations = append(observations, materialsync.GapObservation{
			Class:  m.Item.Class,
			Path:   m.Item.Path,
			Key:    m.Item.Key,
			Reason: reason,
		})
	}
	for _, g := range result.Wanted.Gaps {
		observations = append(observations, materialsync.GapObservation{
			Class:  g.Class,
			Path:   g.Path,
			Reason: g.Reason,
		})
	}
	var unexamined map[materialsync.GapKey]bool
	if len(result.Unexamined) > 0 {
		unexamined = make(map[materialsync.GapKey]bool, len(result.Unexamined))
		for _, item := range result.Unexamined {
			unexamined[materialsync.GapKey{Class: item.Class, Path: item.Path}] = true
		}
	}
	appeared, cleared := comp.gaps.ObservePartial(now, observations, unexamined)
	if a.log != nil {
		for _, g := range appeared {
			a.log.WarnContext(ctx, "material gap appeared",
				"class", string(g.Class), "path", g.Path, "key", g.Key, "reason", g.Reason)
		}
		for _, g := range cleared {
			a.log.InfoContext(ctx, "material gap cleared",
				"class", string(g.Class), "path", g.Path, "key", g.Key, "duration_seconds", g.DurationSeconds)
		}
	}
	a.emitMaterialGapMetrics(now, self)
}

// activeObs resolves the active observability sink: a.obs on a single server or
// business App, or the retained business generation's obs when called on the
// outer closed-member App that drives runMaterialReplication (ADR 0148 decision 6).
func (a *App) activeObs() *observability {
	if a == nil {
		return nil
	}
	if a.obs != nil {
		return a.obs
	}
	g, ok := a.currentClosedBusiness().(*closedBusinessGeneration)
	if !ok || g == nil {
		return nil
	}
	g.phaseMu.Lock()
	b, stopping := g.business, g.stopping
	g.phaseMu.Unlock()
	if stopping || b == nil {
		return nil
	}
	return b.obs
}

func (a *App) emitMaterialGapMetrics(now time.Time, self uint64) {
	obs := a.activeObs()
	if obs == nil {
		return
	}
	snap := a.currentMaterialCompletion().gaps.Snapshot(now)
	classes := materialsync.DataClasses()
	ts := now.UnixMilli()
	samples := make([]proto.MetricSample, 0, len(classes)*2)
	memberLabel := ""
	if self > 0 {
		memberLabel = strconv.FormatUint(self, 10)
	}
	for _, class := range classes {
		summary := snap.Missing[class]
		labels := map[string]string{"node": "server", "class": string(class)}
		if memberLabel != "" {
			labels["member"] = memberLabel
		}
		samples = append(samples,
			proto.MetricSample{Metric: materialsync.MetricMaterialMissing, Labels: labels, Value: float64(summary.Count), TimeMS: ts},
			proto.MetricSample{Metric: materialsync.MetricMaterialMissingOldestSeconds, Labels: labels, Value: float64(summary.OldestSeconds), TimeMS: ts},
		)
	}
	obs.IngestMetrics("server", samples)
}

// completionFetchFile wraps background completion file fetches in
// FetchGuard.DoFresh with the same "file:<digest>" key as on-demand
// clusterMaterialHolder.Fetch so concurrent requests coalesce into a single
// peer transfer without letting the read-path negative cache suppress the next
// full sync retry (ADR 0148 decisions 4 and 5).
func (a *App) completionFetchFile(comp *materialCompletion, bundle *enrollmentBundle) func(context.Context, materialsync.Item) (string, error) {
	return func(ctx context.Context, item materialsync.Item) (string, error) {
		var canonical string
		err := comp.fetchGuard.DoFresh(ctx, "file:"+item.Key, func(flightCtx context.Context) error {
			path, fetchErr := fetchMaterialCopy(withMaterialFetchGuard(flightCtx, &comp.fetchGuard), a.cfg.DataDir, a.store, bundle, item.Key, item.Bytes, false)
			if fetchErr != nil {
				return materialFetchError(fetchErr)
			}
			canonical = path
			return nil
		})
		if err != nil {
			return "", err
		}
		if canonical == "" {
			route, ok := a.store.ClusterSessionRoute()
			if !ok {
				return "", errors.New("this member has no live cluster route")
			}
			receiver, recErr := localMaterialReceiver(a.cfg.DataDir, route.ID)
			if recErr != nil {
				return "", recErr
			}
			canonical = filepath.Join(receiver.root, item.Key[:2], item.Key)
		}
		return canonical, nil
	}
}

// completionFetchPackage wraps background completion package fetches in
// FetchGuard.DoFresh with the same "pkg:<digest>" key as on-demand
// FetchPackage so concurrent requests coalesce while each full sync retries
// fresh (ADR 0148 decisions 4 and 5).
func (a *App) completionFetchPackage(comp *materialCompletion, bundle *enrollmentBundle) func(context.Context, materialsync.Item) error {
	return func(ctx context.Context, item materialsync.Item) error {
		return comp.fetchGuard.DoFresh(ctx, "pkg:"+item.Key, func(flightCtx context.Context) error {
			return materialFetchError(fetchMaterialPackage(withMaterialFetchGuard(flightCtx, &comp.fetchGuard), a.cfg.DataDir, a.store, bundle, item.Key))
		})
	}
}

// memberMaterialsAnswer returns this member's visible material gaps and
// unstable trust-root files for authenticated /api/v1/healthz; nil while
// there are none (ADR 0148 decisions 3 and 6).
func (a *App) memberMaterialsAnswer(now time.Time) *dto.MemberMaterials {
	snap := a.currentMaterialCompletion().gaps.Snapshot(now)
	unstable := a.currentMaterialStability().unstableByClass()
	if len(snap.Missing) == 0 && len(unstable) == 0 {
		return nil
	}
	out := &dto.MemberMaterials{}
	if len(snap.Missing) > 0 {
		out.Missing = make(map[string]dto.MemberMaterialMissing, len(snap.Missing))
		for class, summary := range snap.Missing {
			out.Missing[string(class)] = dto.MemberMaterialMissing{
				Count:         summary.Count,
				OldestSeconds: summary.OldestSeconds,
			}
		}
	}
	if len(unstable) > 0 {
		out.Unstable = make(map[string]int, len(unstable))
		for class, count := range unstable {
			out.Unstable[string(class)] = count
		}
	}
	return out
}

// memberMaterialsObservation returns this member's visible material gaps and
// unstable files in the enrollment listener's wire shape; nil while none exist.
func (a *App) memberMaterialsObservation(now time.Time) *enrollment.ClusterMemberMaterials {
	if a == nil {
		return nil
	}
	return memberMaterialsEnrollment(a.currentMaterialCompletion(), a.currentMaterialStability(), now)
}

func memberMaterialsEnrollment(comp *materialCompletion, stability *materialScanStability, now time.Time) *enrollment.ClusterMemberMaterials {
	var snap materialsync.GapSnapshot
	if comp != nil {
		snap = comp.gaps.Snapshot(now)
	}
	var unstable map[MaterialClass]int
	if stability != nil {
		unstable = stability.unstableByClass()
	}
	if len(snap.Missing) == 0 && len(unstable) == 0 {
		return nil
	}
	out := &enrollment.ClusterMemberMaterials{}
	if len(snap.Missing) > 0 {
		out.Missing = make(map[string]enrollment.ClusterMaterialMissing, len(snap.Missing))
		for class, summary := range snap.Missing {
			out.Missing[string(class)] = enrollment.ClusterMaterialMissing{
				Count:         summary.Count,
				OldestSeconds: summary.OldestSeconds,
			}
		}
	}
	if len(unstable) > 0 {
		out.Unstable = make(map[string]int, len(unstable))
		for class, count := range unstable {
			out.Unstable[string(class)] = count
		}
	}
	return out
}
