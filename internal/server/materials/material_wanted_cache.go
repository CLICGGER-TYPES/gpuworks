//go:build linux && dqlite

package materials

import (
	"context"
	"maps"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// MaterialWantedFullReadEvery is how many incremental derivations run between
// periodic full reads of the replicated tables (ADR 0148 decision 4: at most
// once every 12 full syncs, to clean up and catch anything incremental reads
// missed).
const MaterialWantedFullReadEvery = 12

// IncrementalWantedSource is the read-only snapshot used by the
// incremental wanted-set cache.
type IncrementalWantedSource interface {
	IncrementalRowSource
	MaterialHoldersWithPrefix(ctx context.Context, prefix string) ([]materialmodel.MaterialHolder, error)
}

var _ IncrementalWantedSource = (materialmodel.ReadTx)(nil)

// materialWantedCacheStats reports how many derivations of each kind the cache
// performed, for tests and diagnostics.
type materialWantedCacheStats struct {
	FullReads        uint64
	IncrementalReads uint64
	DeltaChecks      uint64
}

type batchSegmentKey struct {
	batchID string
	seq     int
}

type materialWantedSnapshot struct {
	images             map[uint]materialmodel.MaterialImageRow
	imageWM            materialmodel.MaterialTableWatermark
	packages           [materialmodel.CatalogSourceCount]map[uint]materialmodel.MaterialCatalogPackageRow
	packageWM          [materialmodel.CatalogSourceCount]materialmodel.MaterialTableWatermark
	details            map[uint]materialmodel.MaterialBenchmarkPointRow
	detailWM           materialmodel.MaterialTableWatermark
	logos              map[uint]materialmodel.ModelLogoRow
	logoWM             materialmodel.MaterialTableWatermark
	tokenizers         map[uint]materialmodel.MaterialBenchmarkRunRow
	tokenizerWM        materialmodel.MaterialTableWatermark
	batchFiles         map[string]materialmodel.MaterialBatchFileRow
	batchWM            materialmodel.MaterialBatchWatermark
	batchSegments      map[batchSegmentKey]materialmodel.MaterialBatchResultSegmentRow
	batchSegmentWM     materialmodel.MaterialBatchWatermark
	originals          []string
	originalFaults     []MaterialRowFault
	resolvedPrefixes   map[string]string
	unresolvedPrefixes map[string]struct{}
	knownKeys          map[string]bool
	knownPaths         map[string]bool
}

func newMaterialWantedSnapshot() materialWantedSnapshot {
	snap := materialWantedSnapshot{
		images:             map[uint]materialmodel.MaterialImageRow{},
		details:            map[uint]materialmodel.MaterialBenchmarkPointRow{},
		logos:              map[uint]materialmodel.ModelLogoRow{},
		tokenizers:         map[uint]materialmodel.MaterialBenchmarkRunRow{},
		batchFiles:         map[string]materialmodel.MaterialBatchFileRow{},
		batchSegments:      map[batchSegmentKey]materialmodel.MaterialBatchResultSegmentRow{},
		resolvedPrefixes:   map[string]string{},
		unresolvedPrefixes: map[string]struct{}{},
		knownKeys:          map[string]bool{},
		knownPaths:         map[string]bool{},
	}
	for i := range snap.packages {
		snap.packages[i] = map[uint]materialmodel.MaterialCatalogPackageRow{}
	}
	return snap
}

func (s materialWantedSnapshot) clone() materialWantedSnapshot {
	out := materialWantedSnapshot{
		images:             maps.Clone(s.images),
		imageWM:            s.imageWM,
		packageWM:          s.packageWM,
		details:            maps.Clone(s.details),
		detailWM:           s.detailWM,
		logos:              maps.Clone(s.logos),
		logoWM:             s.logoWM,
		tokenizers:         maps.Clone(s.tokenizers),
		tokenizerWM:        s.tokenizerWM,
		batchFiles:         maps.Clone(s.batchFiles),
		batchWM:            s.batchWM,
		batchSegments:      maps.Clone(s.batchSegments),
		batchSegmentWM:     s.batchSegmentWM,
		resolvedPrefixes:   maps.Clone(s.resolvedPrefixes),
		unresolvedPrefixes: maps.Clone(s.unresolvedPrefixes),
		knownKeys:          maps.Clone(s.knownKeys),
		knownPaths:         maps.Clone(s.knownPaths),
	}
	for i := range s.packages {
		out.packages[i] = maps.Clone(s.packages[i])
	}
	return out
}

// MaterialWantedCache keeps the in-memory watermarks and cached per-table rows
// for ADR 0148 decision 4's incremental wanted-set derivation. Between periodic
// full reads (every 12 full syncs, or after restart, leader change, or read
// failure), each derivation reads only rows added or updated since the last
// watermarks, refreshing an individual table only when its partial-index row
// count diverges from the cache. Sweep re-checks reuse the same watermarks to
// read only the delta since the derivation instead of re-deriving every table.
type MaterialWantedCache struct {
	mu          sync.Mutex
	initialized bool
	forceFull   bool
	sinceFull   int
	revision    uint64
	lastLeader  uint64
	state       materialWantedSnapshot
	stats       materialWantedCacheStats
	// leaderHook overrides leader observation in tests when non-nil.
	leaderHook func(context.Context) (uint64, bool)
}

func (c *MaterialWantedCache) invalidate() {
	c.mu.Lock()
	c.forceFull = true
	c.mu.Unlock()
}

func (c *MaterialWantedCache) snapshotStats() materialWantedCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stats
}

func (c *MaterialWantedCache) observeLeader(ctx context.Context, st materialmodel.Repo) (uint64, bool) {
	c.mu.Lock()
	hook := c.leaderHook
	c.mu.Unlock()
	if hook != nil {
		return hook(ctx)
	}
	return observeMaterialLeader(ctx, st)
}

func observeMaterialLeader(ctx context.Context, st materialmodel.Repo) (uint64, bool) {
	if st == nil {
		return 0, false
	}
	if !st.DatabaseNodeLeader().Known {
		return 0, true
	}
	if _, clustered := st.ClusterSessionRoute(); !clustered {
		return 0, false
	}
	id, err := st.ObservedActionLeader(ctx)
	if err != nil {
		return 0, false
	}
	return id, false
}

// derive derives the wanted set inside tx, performing either a full indexed
// keyset-paginated read or an incremental watermark read. On any read failure
// the cached state is left untouched and the next derivation starts from a
// full read (ADR 0148 decision 4).
func (c *MaterialWantedCache) derive(ctx context.Context, tx IncrementalWantedSource, leaderID uint64, leaderLost bool) (Wanted, error) {
	c.mu.Lock()
	doFull := !c.initialized || c.forceFull || leaderLost ||
		c.sinceFull >= MaterialWantedFullReadEvery ||
		(leaderID != 0 && c.lastLeader != 0 && leaderID != c.lastLeader)
	var base materialWantedSnapshot
	if !doFull {
		base = c.state.clone()
	}
	c.mu.Unlock()

	var next materialWantedSnapshot
	var err error
	if doFull {
		next, err = deriveFullMaterialSnapshot(ctx, tx)
	} else {
		next, err = deriveIncrementalMaterialSnapshot(ctx, tx, base)
	}
	if err != nil {
		c.invalidate()
		return Wanted{}, err
	}

	wanted, err := buildMaterialWantedFromSnapshot(ctx, tx, &next, memberdata.ClassPaths(MaterialBenchmarkInput))
	if err != nil {
		c.invalidate()
		return Wanted{}, err
	}

	c.mu.Lock()
	c.state = next
	c.initialized = true
	c.forceFull = false
	if doFull {
		c.sinceFull = 0
		c.stats.FullReads++
	} else {
		c.sinceFull++
		c.stats.IncrementalReads++
	}
	if leaderID != 0 {
		c.lastLeader = leaderID
	}
	c.revision++
	wanted.revision = c.revision
	c.mu.Unlock()
	return wanted, nil
}

// checkRemovals re-checks whether any path or digest in decided became named
// by a replicated row since wanted was derived. When wanted came from this
// cache's current revision, it reads only rows added or updated since the
// cached watermarks (plus any previously unresolved tokenizer prefixes) without
// mutating the cache or re-deriving all tables. When wanted was not derived
// through this cache (for example, a direct call with an uncached snapshot),
// it falls back to a fresh indexed derivation.
func (c *MaterialWantedCache) checkRemovals(ctx context.Context, tx IncrementalWantedSource, wanted Wanted, decided []string) (map[string]bool, error) {
	c.mu.Lock()
	canDelta := c.initialized && wanted.revision != 0 && wanted.revision == c.revision
	var snap materialDeltaSnapshot
	if canDelta {
		// Published c.state maps are immutable (derive always allocates fresh
		// maps via newMaterialWantedSnapshot or clone), so sharing them
		// read-only here is race-free and avoids copying large tables.
		snap = materialDeltaSnapshot{
			imageWM:            c.state.imageWM,
			images:             c.state.images,
			packageWM:          c.state.packageWM,
			packages:           c.state.packages,
			detailWM:           c.state.detailWM,
			details:            c.state.details,
			logoWM:             c.state.logoWM,
			logos:              c.state.logos,
			tokenizerWM:        c.state.tokenizerWM,
			tokenizers:         c.state.tokenizers,
			batchWM:            c.state.batchWM,
			batchFiles:         c.state.batchFiles,
			batchSegmentWM:     c.state.batchSegmentWM,
			batchSegments:      c.state.batchSegments,
			unresolvedPrefixes: maps.Clone(c.state.unresolvedPrefixes),
			knownKeys:          c.state.knownKeys,
			knownPaths:         c.state.knownPaths,
		}
	}
	c.mu.Unlock()

	if !canDelta {
		fresh, err := WantedAt(ctx, tx)
		if err != nil {
			return nil, err
		}
		named := make(map[string]bool, 2*len(fresh.Items)+len(fresh.Named))
		for _, item := range fresh.Items {
			named[item.Path] = true
			named[item.Key] = true
		}
		for _, name := range fresh.Named {
			named[name] = true
		}
		return named, nil
	}

	deltaNamed, err := readMaterialDeltaNamed(ctx, tx, snap)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.stats.DeltaChecks++
	c.mu.Unlock()

	named := make(map[string]bool, len(deltaNamed))
	maps.Copy(named, deltaNamed)
	for _, entry := range decided {
		if digest, isCopy := materialCopyDigest(entry); isCopy {
			if snap.knownKeys[digest] {
				named[digest] = true
			}
			continue
		}
		if snap.knownPaths[entry] {
			named[entry] = true
		}
	}
	return named, nil
}

func deriveFullMaterialSnapshot(ctx context.Context, tx IncrementalWantedSource) (materialWantedSnapshot, error) {
	snap := newMaterialWantedSnapshot()

	images, wm, err := offlineImageMaterialRowsSince(ctx, tx, materialmodel.MaterialTableWatermark{})
	if err != nil {
		return materialWantedSnapshot{}, err
	}
	snap.imageWM = wm
	for _, row := range images {
		snap.images[row.ID] = row
	}

	for src := materialmodel.CatalogSourceInferenceModel; src < materialmodel.CatalogSourceCount; src++ {
		rows, wm, err := catalogPackageMaterialRowsSince(ctx, tx, src, materialmodel.MaterialTableWatermark{})
		if err != nil {
			return materialWantedSnapshot{}, err
		}
		snap.packageWM[src] = wm
		for _, row := range rows {
			snap.packages[src][row.ID] = row
		}
	}

	details, wm, err := benchmarkDetailMaterialRowsSince(ctx, tx, materialmodel.MaterialTableWatermark{})
	if err != nil {
		return materialWantedSnapshot{}, err
	}
	snap.detailWM = wm
	for _, row := range details {
		snap.details[row.ID] = row
	}

	logos, wm, err := modelLogoMaterialRowsSince(ctx, tx, materialmodel.MaterialTableWatermark{})
	if err != nil {
		return materialWantedSnapshot{}, err
	}
	snap.logoWM = wm
	for _, row := range logos {
		snap.logos[row.ID] = row
	}

	runs, wm, err := benchmarkTokenizerMaterialRowsSince(ctx, tx, materialmodel.MaterialTableWatermark{})
	if err != nil {
		return materialWantedSnapshot{}, err
	}
	snap.tokenizerWM = wm
	for _, row := range runs {
		snap.tokenizers[row.ID] = row
	}

	counts, err := readMaterialTableCounts(ctx, tx)
	if err != nil {
		return materialWantedSnapshot{}, err
	}

	files, bwm, _, err := batchFileMaterialRowsSince(ctx, tx, materialmodel.MaterialBatchWatermark{})
	if err != nil {
		return materialWantedSnapshot{}, err
	}
	bwm.TotalCount = counts.BatchFilesTotal
	bwm.ZeroDigestCount = counts.BatchFilesWithoutDigest()
	snap.batchWM = bwm
	for _, row := range files {
		snap.batchFiles[row.ID] = row
	}

	segments, swm, _, err := batchResultSegmentMaterialRowsSince(ctx, tx, materialmodel.MaterialBatchWatermark{})
	if err != nil {
		return materialWantedSnapshot{}, err
	}
	snap.batchSegmentWM = swm
	for _, row := range segments {
		snap.batchSegments[batchSegmentKey{batchID: row.BatchID, seq: row.Seq}] = row
	}

	snap.originals, snap.originalFaults, err = catalogOriginalDigests(ctx, tx)
	return snap, err
}

func deriveIncrementalMaterialSnapshot(ctx context.Context, tx IncrementalWantedSource, snap materialWantedSnapshot) (materialWantedSnapshot, error) {
	counts, err := readMaterialTableCounts(ctx, tx)
	if err != nil {
		return materialWantedSnapshot{}, err
	}

	if err := syncTableIncremental(
		counts.Images, snap.images, &snap.imageWM,
		func(wm materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialImageRow, materialmodel.MaterialTableWatermark, error) {
			return offlineImageMaterialRowsSince(ctx, tx, wm)
		},
		func(r materialmodel.MaterialImageRow) uint { return r.ID },
	); err != nil {
		return materialWantedSnapshot{}, err
	}

	for src := materialmodel.CatalogSourceInferenceModel; src < materialmodel.CatalogSourceCount; src++ {
		if err := syncTableIncremental(
			counts.CatalogPackages[src], snap.packages[src], &snap.packageWM[src],
			func(wm materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialCatalogPackageRow, materialmodel.MaterialTableWatermark, error) {
				return catalogPackageMaterialRowsSince(ctx, tx, src, wm)
			},
			func(r materialmodel.MaterialCatalogPackageRow) uint { return r.ID },
		); err != nil {
			return materialWantedSnapshot{}, err
		}
	}

	if err := syncTableIncremental(
		counts.Details, snap.details, &snap.detailWM,
		func(wm materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialBenchmarkPointRow, materialmodel.MaterialTableWatermark, error) {
			return benchmarkDetailMaterialRowsSince(ctx, tx, wm)
		},
		func(r materialmodel.MaterialBenchmarkPointRow) uint { return r.ID },
	); err != nil {
		return materialWantedSnapshot{}, err
	}

	if err := syncTableIncremental(
		counts.Logos, snap.logos, &snap.logoWM,
		func(wm materialmodel.MaterialTableWatermark) ([]materialmodel.ModelLogoRow, materialmodel.MaterialTableWatermark, error) {
			return modelLogoMaterialRowsSince(ctx, tx, wm)
		},
		func(r materialmodel.ModelLogoRow) uint { return r.ID },
	); err != nil {
		return materialWantedSnapshot{}, err
	}

	if err := syncTableIncremental(
		counts.Tokenizers, snap.tokenizers, &snap.tokenizerWM,
		func(wm materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialBenchmarkRunRow, materialmodel.MaterialTableWatermark, error) {
			return benchmarkTokenizerMaterialRowsSince(ctx, tx, wm)
		},
		func(r materialmodel.MaterialBenchmarkRunRow) uint { return r.ID },
	); err != nil {
		return materialWantedSnapshot{}, err
	}

	// batch_files: incremental by rowid with anchor verification plus
	// total/zero-digest count checks to catch rowid reuse, deletions, and
	// in-place TakeOverBatchFileDigest updates.
	liveZero := counts.BatchFilesWithoutDigest()
	if counts.BatchFiles == 0 {
		clear(snap.batchFiles)
		snap.batchWM = materialmodel.MaterialBatchWatermark{TotalCount: counts.BatchFilesTotal, ZeroDigestCount: liveZero}
	} else {
		readWM := snap.batchWM
		if liveZero != snap.batchWM.ZeroDigestCount || counts.BatchFilesTotal < snap.batchWM.TotalCount {
			readWM = materialmodel.MaterialBatchWatermark{}
		}
		batchDelta, nextBatchWM, fullRefresh, err := batchFileMaterialRowsSince(ctx, tx, readWM)
		if err != nil {
			return materialWantedSnapshot{}, err
		}
		if fullRefresh {
			clear(snap.batchFiles)
		}
		for _, row := range batchDelta {
			snap.batchFiles[row.ID] = row
		}
		if !fullRefresh && int64(len(snap.batchFiles)) != counts.BatchFiles {
			allFiles, freshWM, _, err := batchFileMaterialRowsSince(ctx, tx, materialmodel.MaterialBatchWatermark{})
			if err != nil {
				return materialWantedSnapshot{}, err
			}
			clear(snap.batchFiles)
			for _, row := range allFiles {
				snap.batchFiles[row.ID] = row
			}
			nextBatchWM = freshWM
		}
		nextBatchWM.TotalCount = counts.BatchFilesTotal
		nextBatchWM.ZeroDigestCount = liveZero
		snap.batchWM = nextBatchWM
	}

	// batch_result_segments: incremental by rowid with anchor verification to
	// catch rowid reuse after FinishBatch deletes the highest-rowid segment.
	if counts.BatchResultSegments == 0 {
		clear(snap.batchSegments)
		snap.batchSegmentWM = materialmodel.MaterialBatchWatermark{}
	} else {
		segDelta, nextSegWM, fullRefresh, err := batchResultSegmentMaterialRowsSince(ctx, tx, snap.batchSegmentWM)
		if err != nil {
			return materialWantedSnapshot{}, err
		}
		if fullRefresh {
			clear(snap.batchSegments)
		}
		for _, row := range segDelta {
			snap.batchSegments[batchSegmentKey{batchID: row.BatchID, seq: row.Seq}] = row
		}
		if !fullRefresh && int64(len(snap.batchSegments)) != counts.BatchResultSegments {
			allSegs, freshWM, _, err := batchResultSegmentMaterialRowsSince(ctx, tx, materialmodel.MaterialBatchWatermark{})
			if err != nil {
				return materialWantedSnapshot{}, err
			}
			clear(snap.batchSegments)
			for _, row := range allSegs {
				snap.batchSegments[batchSegmentKey{batchID: row.BatchID, seq: row.Seq}] = row
			}
			nextSegWM = freshWM
		}
		snap.batchSegmentWM = nextSegWM
	}

	snap.originals, snap.originalFaults, err = catalogOriginalDigests(ctx, tx)
	return snap, err
}

// syncTableIncremental reads rows added or updated since *wm, merges them into
// cache, and refreshes only this single table when its live partial-index
// count diverges from len(cache) (detecting deletions, cleared columns, or
// un-timestamped backfills without scanning any other table).
func syncTableIncremental[T any](
	liveCount int64,
	cache map[uint]T,
	wm *materialmodel.MaterialTableWatermark,
	read func(materialmodel.MaterialTableWatermark) ([]T, materialmodel.MaterialTableWatermark, error),
	idOf func(T) uint,
) error {
	if liveCount == 0 {
		clear(cache)
		*wm = materialmodel.MaterialTableWatermark{}
		return nil
	}
	delta, nextWM, err := read(*wm)
	if err != nil {
		return err
	}
	for _, row := range delta {
		cache[idOf(row)] = row
	}
	*wm = nextWM
	if int64(len(cache)) != liveCount {
		all, freshWM, err := read(materialmodel.MaterialTableWatermark{})
		if err != nil {
			return err
		}
		clear(cache)
		for _, row := range all {
			cache[idOf(row)] = row
		}
		*wm = freshWM
	}
	return nil
}

// deriveWanted derives the wanted set through c's incremental cache in one
// read-only snapshot, records it as c's last derivation, and returns it.
func (c *Completion) deriveWanted(ctx context.Context, st materialmodel.Repo, read func(context.Context, func(materialmodel.ReadTx) error) error) (Wanted, error) {
	if read == nil {
		if st == nil {
			return Wanted{}, errNoRepo
		}
		read = st.WithMaterialReadTx
	}
	leaderID, leaderLost := c.wantedCache.observeLeader(ctx, st)
	readAt := time.Now()
	var wanted Wanted
	err := read(ctx, func(tx materialmodel.ReadTx) error {
		var err error
		wanted, err = c.wantedCache.derive(ctx, tx, leaderID, leaderLost)
		return err
	})
	if err != nil {
		c.wantedCache.invalidate()
		return Wanted{}, err
	}
	wanted.readAt = readAt
	c.remember(wanted)
	return wanted, nil
}

// checkRemovalsAgainstRows runs the pre-removal read-only check for decided
// using c's incremental watermarks so deletion never re-derives every table.
func (c *Completion) checkRemovalsAgainstRows(ctx context.Context, st materialmodel.Repo, wanted Wanted, decided []string) (map[string]bool, error) {
	var named map[string]bool
	if err := st.WithMaterialReadTx(ctx, func(tx materialmodel.ReadTx) error {
		var err error
		named, err = c.wantedCache.checkRemovals(ctx, tx, wanted, decided)
		return err
	}); err != nil {
		return nil, err
	}
	return named, nil
}
