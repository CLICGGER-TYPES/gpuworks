package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"gpuworks.ai/gpuworks/internal/server/metering"
	"gpuworks.ai/gpuworks/internal/server/rollup"
)

// ErrStatsWriteRolledBack marks a failed statistics write that certainly did
// not commit (failed before commit was asked for). Its deltas can go back to
// the accumulators; any other failure leaves the outcome unknown and keeps
// them pending until resolved against metering_writers.last_flush_ms
// (ADR 0120 decision 4.4).
var ErrStatsWriteRolledBack = errors.New("statistics write rolled back")

// PendingStats is a service quality and GPU write whose outcome was unknown
// when it failed: its stamp and the deltas it carried.
type PendingStats struct {
	Stamp   int64
	Quality map[rollup.QualityKey]rollup.Quality
	GPUs    map[rollup.GPUKey]rollup.GPU
	Models  map[rollup.GPUKey]string
}

// StatsFlush is one member's periodic flush of service quality and GPU
// utilization deltas into the replicated database, sharing the process's
// metering_writers row for idempotency (ADR 0120 decision 4.4).
type StatsFlush struct {
	Writer       string
	MemberID     int64
	AtMS         int64
	Stamp        int64
	Quality      map[rollup.QualityKey]rollup.Quality
	GPUs         map[rollup.GPUKey]rollup.GPU
	Models       map[rollup.GPUKey]string
	PendingUsage []PendingUsage
	PendingStats []PendingStats
	Final        bool
	RowSeen      bool
}

// StatsFlushResult is what a FlushStats call wrote and resolved.
type StatsFlushResult struct {
	QualityRows           int
	GPURows               int
	ResolvedStats         int
	DroppedStats          int
	DroppedStatsRows      int
	UsageRows             int
	LateUsageRows         int
	ResolvedUsage         int
	DroppedUsage          int
	DroppedUsageRows      int
	DroppedUsageRequests  int64
	DroppedRecordedHourMS int64
}

// FlushStats writes a member's service quality and GPU deltas in one
// transaction alongside its metering_writers.last_flush_ms stamp. Any pending
// unknown-outcome usage or stats writes are resolved against the stored
// last_flush_ms before the stamp advances, so a commit that succeeded despite
// a transport error is never counted twice.
func (s *Store) FlushStats(ctx context.Context, f StatsFlush) (StatsFlushResult, error) {
	var out StatsFlushResult
	if f.Writer == "" {
		return out, fmt.Errorf("%w: a statistics write names its writer", ErrStatsWriteRolledBack)
	}
	if f.Final {
		ctx = withStopCallClass(ctx, stopCallFinalUsage)
	}
	committing := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		out = StatsFlushResult{}
		var row MeteringWriter
		found := true
		if err := tx.Where("id = ?", f.Writer).Take(&row).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			found = false
		} else if err != nil {
			return err
		}
		if len(f.PendingUsage) > 0 {
			usageDelta := map[rollup.UsageKey]rollup.Usage{}
			droppedKeys := map[rollup.UsageKey]bool{}
			for _, p := range f.PendingUsage {
				switch {
				case found && p.Stamp <= row.LastFlushMS:
					out.ResolvedUsage++
					continue
				case !found && (f.RowSeen || metering.MayBeForgotten(p.Stamp, f.AtMS)):
					out.DroppedUsage++
					for k, u := range p.Delta {
						droppedKeys[k] = true
						out.DroppedUsageRequests += u.Requests
					}
					continue
				}
				for k, u := range p.Delta {
					sum := usageDelta[k]
					sum.Add(u)
					usageDelta[k] = sum
				}
			}
			out.DroppedUsageRows = len(droppedKeys)
			if len(usageDelta) > 0 {
				moved, late, err := moveFromClosedHours(tx, usageDelta)
				if err != nil {
					return err
				}
				out.UsageRows, out.LateUsageRows = len(moved), late
				if err := s.addUsageTx(tx, moved, keylessRequestTenant); err != nil {
					return err
				}
			}
			if out.DroppedUsageRows > 0 {
				var err error
				if out.DroppedRecordedHourMS, err = countDroppedRows(tx, f.AtMS, out.DroppedUsageRows); err != nil {
					return err
				}
			}
		}
		qualityDelta, gpuDelta, models, resolved, dropped, droppedRows := mergePendingStats(found, row.LastFlushMS, f.RowSeen, f.AtMS, f.PendingStats, f.Quality, f.GPUs, f.Models)
		out.ResolvedStats, out.DroppedStats, out.DroppedStatsRows = resolved, dropped, droppedRows
		out.QualityRows, out.GPURows = len(qualityDelta), len(gpuDelta)
		if len(qualityDelta) > 0 {
			if err := s.addQualityTx(tx, qualityDelta, keylessQualityTenant); err != nil {
				return err
			}
		}
		if len(gpuDelta) > 0 {
			if err := addGPUsTx(tx, gpuDelta, models); err != nil {
				return err
			}
		}
		// When no writer row exists yet, leave FlushedThroughMS at 0 so
		// metering periods stay open until FlushTokenUsage commits and
		// advances the watermark (ADR 0103). When a row exists, preserve
		// its FlushedThroughMS unchanged.
		var watermark int64
		memberID := f.MemberID
		if found {
			watermark = row.FlushedThroughMS
			if memberID == 0 {
				memberID = row.MemberID
			}
		}
		next := MeteringWriter{ID: f.Writer, MemberID: memberID, FlushedThroughMS: watermark, LastFlushMS: f.Stamp}
		if err := tx.Save(&next).Error; err != nil {
			return err
		}
		committing = true
		return nil
	})
	if err != nil && !committing {
		err = fmt.Errorf("%w: %w", ErrStatsWriteRolledBack, err)
	}
	return out, err
}

func (s *Store) applyPendingStatsTx(tx *gorm.DB, found bool, lastFlushMS int64, rowSeen bool, atMS int64, pending []PendingStats) (dropped, droppedRows int, err error) {
	qualityDelta, gpuDelta, models, _, dropped, droppedRows := mergePendingStats(found, lastFlushMS, rowSeen, atMS, pending, nil, nil, nil)
	if len(qualityDelta) > 0 {
		if err := s.addQualityTx(tx, qualityDelta, keylessQualityTenant); err != nil {
			return 0, 0, err
		}
	}
	if len(gpuDelta) > 0 {
		if err := addGPUsTx(tx, gpuDelta, models); err != nil {
			return 0, 0, err
		}
	}
	return dropped, droppedRows, nil
}

func mergePendingStats(
	found bool,
	lastFlushMS int64,
	rowSeen bool,
	atMS int64,
	pending []PendingStats,
	curQuality map[rollup.QualityKey]rollup.Quality,
	curGPUs map[rollup.GPUKey]rollup.GPU,
	curModels map[rollup.GPUKey]string,
) (map[rollup.QualityKey]rollup.Quality, map[rollup.GPUKey]rollup.GPU, map[rollup.GPUKey]string, int, int, int) {
	quality := make(map[rollup.QualityKey]rollup.Quality, len(curQuality))
	gpus := make(map[rollup.GPUKey]rollup.GPU, len(curGPUs))
	models := make(map[rollup.GPUKey]string, len(curModels))
	addQ := func(from map[rollup.QualityKey]rollup.Quality) {
		for k, q := range from {
			sum := quality[k]
			sum.Add(q)
			quality[k] = sum
		}
	}
	addG := func(from map[rollup.GPUKey]rollup.GPU, m map[rollup.GPUKey]string) {
		for k, g := range from {
			sum := gpus[k]
			sum.Add(g)
			gpus[k] = sum
		}
		for k, name := range m {
			if name != "" {
				models[k] = name
			}
		}
	}
	resolved, dropped := 0, 0
	var droppedQ map[rollup.QualityKey]bool
	var droppedG map[rollup.GPUKey]bool
	for _, p := range pending {
		switch {
		case found && p.Stamp <= lastFlushMS:
			resolved++
			continue
		case !found && (rowSeen || metering.MayBeForgotten(p.Stamp, atMS)):
			dropped++
			if len(p.Quality) > 0 {
				if droppedQ == nil {
					droppedQ = map[rollup.QualityKey]bool{}
				}
				for k := range p.Quality {
					droppedQ[k] = true
				}
			}
			if len(p.GPUs) > 0 {
				if droppedG == nil {
					droppedG = map[rollup.GPUKey]bool{}
				}
				for k := range p.GPUs {
					droppedG[k] = true
				}
			}
			continue
		}
		addQ(p.Quality)
		addG(p.GPUs, p.Models)
	}
	addQ(curQuality)
	addG(curGPUs, curModels)
	return quality, gpus, models, resolved, dropped, len(droppedQ) + len(droppedG)
}

func keylessQualityTenant(rollup.QualityKey) TenantID { return DefaultTenantID }

// AddQuality adds a quality delta directly to the replicated database (for
// experience seeding and tests). Live flushes use FlushStats.
func (s *Store) AddQuality(ctx context.Context, delta map[rollup.QualityKey]rollup.Quality) error {
	if len(delta) == 0 {
		return nil
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return s.addQualityTx(tx, delta, keylessQualityTenant)
	})
}

// AddQualityBackfill adds a quality delta filled from the request log and
// updates stats_rollup_state in the same transaction.
func (s *Store) AddQualityBackfill(ctx context.Context, delta map[rollup.QualityKey]rollup.Quality, throughMS int64, done bool) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if len(delta) > 0 {
			tenantOf, err := qualityBackfillTenants(tx, delta)
			if err != nil {
				return err
			}
			if err := s.addQualityTx(tx, delta, tenantOf); err != nil {
				return err
			}
		}
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "id"}},
			DoUpdates: clause.AssignmentColumns([]string{"quality_backfill_through_ms", "quality_backfill_done"}),
		}).Create(&StatsRollupState{
			ID:                       1,
			QualityBackfillThroughMS: throughMS,
			QualityBackfillDone:      done,
		}).Error
	})
}

// AddGPUs adds a GPU utilization delta directly to the replicated database
// (for experience seeding and tests). Live flushes use FlushStats.
func (s *Store) AddGPUs(ctx context.Context, delta map[rollup.GPUKey]rollup.GPU, models map[rollup.GPUKey]string) error {
	if len(delta) == 0 {
		return nil
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return addGPUsTx(tx, delta, models)
	})
}

func (s *Store) addQualityTx(tx *gorm.DB, delta map[rollup.QualityKey]rollup.Quality, unnamed func(rollup.QualityKey) TenantID) error {
	byTenant := map[TenantID]map[rollup.QualityKey]rollup.Quality{}
	for k, q := range delta {
		tenant := TenantID(k.TenantID)
		if tenant == 0 {
			tenant = unnamed(k)
		}
		k.TenantID = uint(tenant)
		rows := byTenant[tenant]
		if rows == nil {
			rows = map[rollup.QualityKey]rollup.Quality{}
			byTenant[tenant] = rows
		}
		sum := rows[k]
		sum.Add(q)
		rows[k] = sum
	}
	for _, tenant := range slices.Sorted(maps.Keys(byTenant)) {
		if err := s.InTenant(tenant).addQualityHours(tx, byTenant[tenant]); err != nil {
			return err
		}
	}
	return nil
}

func qualityBackfillTenants(tx *gorm.DB, delta map[rollup.QualityKey]rollup.Quality) (func(rollup.QualityKey) TenantID, error) {
	var depIDs []uint
	for k := range delta {
		if k.TenantID == 0 && k.DeploymentID != 0 {
			depIDs = append(depIDs, k.DeploymentID)
		}
	}
	deps, err := deploymentTenantsForStats(tx, uniqueIDs(depIDs))
	if err != nil {
		return nil, err
	}
	return func(k rollup.QualityKey) TenantID {
		if tenant, ok := deps[k.DeploymentID]; ok {
			return tenant
		}
		return DefaultTenantID
	}, nil
}

func deploymentTenantsForStats(tx *gorm.DB, ids []uint) (map[uint]TenantID, error) {
	if len(ids) == 0 {
		return map[uint]TenantID{}, nil
	}
	deps, err := deploymentTenants(tx, ids)
	if err != nil {
		return nil, err
	}
	var gone []uint
	for _, id := range ids {
		if _, ok := deps[id]; !ok {
			gone = append(gone, id)
		}
	}
	if len(gone) == 0 {
		return deps, nil
	}
	var rows []struct {
		ID       uint
		TenantID TenantID
	}
	if err := acrossTenants(tx).db.Model(&DeletedDeployment{}).Select("id", "tenant_id").Where("id IN ?", gone).Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, r := range rows {
		deps[r.ID] = r.TenantID
	}
	return deps, nil
}

func gpuAddAssignments(table string, withModel bool) clause.Set {
	m := map[string]any{
		"util_sum":     gorm.Expr(table + ".util_sum + excluded.util_sum"),
		"util_n":       gorm.Expr(table + ".util_n + excluded.util_n"),
		"util_max":     gorm.Expr("MAX(" + table + ".util_max, excluded.util_max)"),
		"mem_used_sum": gorm.Expr(table + ".mem_used_sum + excluded.mem_used_sum"),
		"mem_used_n":   gorm.Expr(table + ".mem_used_n + excluded.mem_used_n"),
		"mem_used_max": gorm.Expr("MAX(" + table + ".mem_used_max, excluded.mem_used_max)"),
		"mem_total":    gorm.Expr("MAX(" + table + ".mem_total, excluded.mem_total)"),
		"power_sum":    gorm.Expr(table + ".power_sum + excluded.power_sum"),
		"power_n":      gorm.Expr(table + ".power_n + excluded.power_n"),
		"temp_sum":     gorm.Expr(table + ".temp_sum + excluded.temp_sum"),
		"temp_n":       gorm.Expr(table + ".temp_n + excluded.temp_n"),
		"temp_max":     gorm.Expr("MAX(" + table + ".temp_max, excluded.temp_max)"),
	}
	if withModel {
		m["gpu_model"] = gorm.Expr("CASE WHEN excluded.gpu_model <> '' THEN excluded.gpu_model ELSE " + table + ".gpu_model END")
	}
	return clause.Assignments(m)
}

func addGPUsTx(tx *gorm.DB, delta map[rollup.GPUKey]rollup.GPU, models map[rollup.GPUKey]string) error {
	if len(delta) == 0 {
		return nil
	}
	// Resolve stored gpu_model for any card whose caller-provided model is
	// empty so gpu_node_hourly and gpu_model_hourly keep the card's model.
	existingModels := map[rollup.GPUKey]string{}
	needHours := map[int64]bool{}
	needNodes := map[string]bool{}
	for k := range delta {
		named := k
		named.HourMS = 0
		if models[named] == "" {
			needHours[k.HourMS] = true
			needNodes[k.NodeUUID] = true
		}
	}
	if len(needHours) > 0 {
		hours := slices.Sorted(maps.Keys(needHours))
		nodes := slices.Sorted(maps.Keys(needNodes))
		for start := 0; start < len(nodes); start += statsWriteBatch {
			end := min(start+statsWriteBatch, len(nodes))
			var found []struct {
				HourMS   int64
				NodeUUID string
				GPUIndex int
				GPUUUID  string
				GPUModel string
			}
			if err := tx.Model(&GPUHourly{}).
				Select("hour_ms, node_uuid, gpu_index, gpu_uuid, gpu_model").
				Where("hour_ms IN ? AND node_uuid IN ?", hours, nodes[start:end]).
				Scan(&found).Error; err != nil {
				return err
			}
			for _, f := range found {
				if f.GPUModel != "" {
					existingModels[rollup.GPUKey{HourMS: f.HourMS, NodeUUID: f.NodeUUID, GPUIndex: f.GPUIndex, GPUUUID: f.GPUUUID}] = f.GPUModel
				}
			}
		}
	}
	type nodeKey struct {
		hour        int64
		node, model string
	}
	type modelKey struct {
		hour  int64
		model string
	}
	keys := slices.SortedFunc(maps.Keys(delta), func(a, b rollup.GPUKey) int {
		return cmp.Or(cmp.Compare(a.HourMS, b.HourMS), cmp.Compare(a.NodeUUID, b.NodeUUID), cmp.Compare(a.GPUIndex, b.GPUIndex), cmp.Compare(a.GPUUUID, b.GPUUUID))
	})
	cardRows := make([]GPUHourly, 0, len(keys))
	nodeSums := map[nodeKey]*rollup.GPU{}
	modelSums := map[modelKey]*rollup.GPU{}
	add := func(cur *rollup.GPU, g rollup.GPU) *rollup.GPU {
		if cur == nil {
			cur = &rollup.GPU{}
		}
		cur.Add(g)
		return cur
	}
	for _, k := range keys {
		g := delta[k]
		named := k
		named.HourMS = 0
		model := models[named]
		if model == "" {
			model = existingModels[k]
		}
		cardRows = append(cardRows, GPUHourly{
			HourMS: k.HourMS, NodeUUID: k.NodeUUID, GPUIndex: k.GPUIndex, GPUUUID: k.GPUUUID, GPUModel: model,
			GPUStatsCounts: gpuStatsCountsFrom(g),
		})
		nk := nodeKey{k.HourMS, k.NodeUUID, model}
		nodeSums[nk] = add(nodeSums[nk], g)
		mk := modelKey{k.HourMS, model}
		modelSums[mk] = add(modelSums[mk], g)
	}
	cardUpsert := clause.OnConflict{
		Columns:   []clause.Column{{Name: "hour_ms"}, {Name: "node_uuid"}, {Name: "gpu_index"}, {Name: "gpu_uuid"}},
		DoUpdates: gpuAddAssignments("gpu_hourly", true),
	}
	if err := tx.Clauses(cardUpsert).CreateInBatches(&cardRows, statsWriteBatch).Error; err != nil {
		return err
	}
	nodeKeys := slices.SortedFunc(maps.Keys(nodeSums), func(a, b nodeKey) int {
		return cmp.Or(cmp.Compare(a.hour, b.hour), cmp.Compare(a.node, b.node), cmp.Compare(a.model, b.model))
	})
	nodeRows := make([]GPUNodeHourly, len(nodeKeys))
	for i, nk := range nodeKeys {
		nodeRows[i] = GPUNodeHourly{HourMS: nk.hour, NodeUUID: nk.node, GPUModel: nk.model, GPUStatsCounts: gpuStatsCountsFrom(*nodeSums[nk])}
	}
	nodeUpsert := clause.OnConflict{
		Columns:   []clause.Column{{Name: "hour_ms"}, {Name: "node_uuid"}, {Name: "gpu_model"}},
		DoUpdates: gpuAddAssignments("gpu_node_hourly", false),
	}
	if err := tx.Clauses(nodeUpsert).CreateInBatches(&nodeRows, statsWriteBatch).Error; err != nil {
		return err
	}
	modelKeys := slices.SortedFunc(maps.Keys(modelSums), func(a, b modelKey) int {
		return cmp.Or(cmp.Compare(a.hour, b.hour), cmp.Compare(a.model, b.model))
	})
	modelRows := make([]GPUModelHourly, len(modelKeys))
	for i, mk := range modelKeys {
		modelRows[i] = GPUModelHourly{HourMS: mk.hour, GPUModel: mk.model, GPUStatsCounts: gpuStatsCountsFrom(*modelSums[mk])}
	}
	modelUpsert := clause.OnConflict{
		Columns:   []clause.Column{{Name: "hour_ms"}, {Name: "gpu_model"}},
		DoUpdates: gpuAddAssignments("gpu_model_hourly", false),
	}
	return tx.Clauses(modelUpsert).CreateInBatches(&modelRows, statsWriteBatch).Error
}
