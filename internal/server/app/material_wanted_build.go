//go:build linux && dqlite

package app

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"path"
	"slices"

	"gpuworks.ai/gpuworks/internal/benchrun"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// buildMaterialWantedFromSnapshot turns snap's cached rows into the canonical
// sorted materialWanted, resolving any uncached tokenizer prefixes through tx
// and recording snap.knownKeys/knownPaths for O(1) sweep lookup.
func buildMaterialWantedFromSnapshot(ctx context.Context, tx materialWantedSource, snap *materialWantedSnapshot, inputPaths []memberdata.Path) (materialWanted, error) {
	var result materialWanted
	add := func(class MaterialClass, key, name string, bytes int64) {
		dir, _ := memberdata.ClassDir(class)
		result.Items = append(result.Items, materialsync.Item{Class: class, Key: key, Path: path.Join(dir, name), Bytes: bytes})
	}

	imageDir, _ := memberdata.ClassDir(MaterialOfflineImage)
	for _, id := range slices.Sorted(maps.Keys(snap.images)) {
		row := snap.images[id]
		kept, fault, named := classifyOfflineImageRow(row.ID, row.OfflineBlobPath, row.OfflineBlobSHA256, row.OfflineBlobBytes)
		if fault != nil {
			result.Faults = append(result.Faults, *fault)
		}
		if named != "" {
			result.Named = append(result.Named, path.Join(imageDir, named))
		}
		if kept {
			add(MaterialOfflineImage, row.OfflineBlobSHA256, row.OfflineBlobPath, row.OfflineBlobBytes)
		}
	}

	pkgDigests := map[string]struct{}{}
	for src := store.CatalogSourceInferenceModel; src < store.CatalogSourceCount; src++ {
		for _, id := range slices.Sorted(maps.Keys(snap.packages[src])) {
			digests, fault := classifyCatalogPackageRow(snap.packages[src][id])
			if fault != nil {
				result.Faults = append(result.Faults, *fault)
				continue
			}
			for _, d := range digests {
				pkgDigests[d] = struct{}{}
			}
		}
	}
	for _, digest := range slices.Sorted(maps.Keys(pkgDigests)) {
		add(MaterialCatalogPackage, digest, digest, 0)
	}

	for _, id := range slices.Sorted(maps.Keys(snap.details)) {
		row := snap.details[id]
		name, digest, fault := classifyBenchmarkDetailRow(row.ID, row.RunID, row.Seq, row.DetailPath)
		if fault != nil {
			result.Faults = append(result.Faults, *fault)
			continue
		}
		add(MaterialBenchmarkDetail, digest, name, 0)
	}

	for _, id := range slices.Sorted(maps.Keys(snap.logos)) {
		row := snap.logos[id]
		name, digest, fault := classifyModelLogoRow(row.ID, row.LogoPath)
		if fault != nil {
			result.Faults = append(result.Faults, *fault)
			continue
		}
		add(MaterialModelLogo, digest, name, 0)
	}

	if err := wantTokenizersFromSnapshot(ctx, tx, snap, inputPaths, &result); err != nil {
		return materialWanted{}, err
	}

	for _, id := range slices.Sorted(maps.Keys(snap.batchFiles)) {
		row := snap.batchFiles[id]
		if fault := classifyBatchFileRow(row.ID); fault != nil {
			result.Faults = append(result.Faults, *fault)
			continue
		}
		add(MaterialBatchFile, row.SHA256, row.ID, row.Bytes)
	}

	segKeys := slices.Collect(maps.Keys(snap.batchSegments))
	slices.SortFunc(segKeys, func(a, b batchSegmentKey) int {
		return cmp.Or(cmp.Compare(a.batchID, b.batchID), cmp.Compare(a.seq, b.seq))
	})
	for _, key := range segKeys {
		seg := snap.batchSegments[key]
		file, fault := classifyBatchResultSegmentRow(seg.BatchID, seg.Seq, seg.SHA256, seg.Bytes)
		if fault != nil {
			result.Faults = append(result.Faults, *fault)
			continue
		}
		add(MaterialBatchFile, file.SHA256, file.ID, file.Bytes)
	}

	items, conflicts := materialsync.Settle(result.Items)
	result.Items = items
	for _, conflict := range conflicts {
		result.Faults = append(result.Faults, MaterialRowFault{Class: conflict.Class, Row: conflict.Path, Reason: "rows give the file different contents"})
	}

	knownKeys := make(map[string]bool, len(result.Items))
	knownPaths := make(map[string]bool, len(result.Items)+len(result.Named))
	for _, item := range result.Items {
		knownKeys[item.Key] = true
		knownPaths[item.Path] = true
	}
	for _, name := range result.Named {
		knownPaths[name] = true
	}
	snap.knownKeys = knownKeys
	snap.knownPaths = knownPaths
	return result, nil
}

func wantTokenizersFromSnapshot(ctx context.Context, tx materialWantedSource, snap *materialWantedSnapshot, inputPaths []memberdata.Path, result *materialWanted) error {
	tokenizerDir, placed := "", len(inputPaths) == 1
	if placed {
		tokenizerDir = path.Dir(inputPaths[0].Name)
	}
	seenName := map[string]struct{}{}
	activePrefixes := map[string]struct{}{}
	unresolved := map[string]struct{}{}
	for _, id := range slices.Sorted(maps.Keys(snap.tokenizers)) {
		run := snap.tokenizers[id]
		file, named := benchrun.TokenizerFileRef(run.TokenizerRef)
		if !named {
			continue
		}
		if !benchrun.ManagedTokenizerRef(file, run.LoadOrigin) {
			if benchrun.ServerReadsTokenizer(run.LoadOrigin) {
				result.UnmanagedTokenizerRuns = append(result.UnmanagedTokenizerRuns, run.ID)
			}
			continue
		}
		name, ok := benchrun.ManagedTokenizerName(file)
		if !ok {
			continue
		}
		if _, done := seenName[name]; done {
			continue
		}
		seenName[name] = struct{}{}
		prefix, ok := benchexec.TokenizerDigestPrefix(name)
		if !ok {
			result.Faults = append(result.Faults, MaterialRowFault{
				Class:  MaterialBenchmarkInput,
				Row:    fmt.Sprintf("benchmark run %d", run.ID),
				Reason: "the tokenizer is not named by its content",
			})
			continue
		}
		if !placed {
			result.Gaps = append(result.Gaps, materialWantedGap{
				Class:  MaterialBenchmarkInput,
				Path:   name,
				Reason: "benchmark tokenizers have no one place in the data directory",
			})
			continue
		}
		activePrefixes[prefix] = struct{}{}
		digest, ok := snap.resolvedPrefixes[prefix]
		if !ok {
			var reason string
			var err error
			digest, reason, err = resolveMaterialDigestPrefix(ctx, tx, prefix)
			if err != nil {
				return err
			}
			if reason != "" {
				unresolved[prefix] = struct{}{}
				result.Gaps = append(result.Gaps, materialWantedGap{
					Class:  MaterialBenchmarkInput,
					Path:   path.Join(tokenizerDir, name),
					Reason: reason,
				})
				continue
			}
			snap.resolvedPrefixes[prefix] = digest
		}
		result.Items = append(result.Items, materialsync.Item{
			Class: MaterialBenchmarkInput,
			Key:   digest,
			Path:  path.Join(tokenizerDir, name),
		})
	}
	for prefix := range snap.resolvedPrefixes {
		if _, live := activePrefixes[prefix]; !live {
			delete(snap.resolvedPrefixes, prefix)
		}
	}
	snap.unresolvedPrefixes = unresolved
	return nil
}

type materialDeltaSnapshot struct {
	imageWM            store.MaterialTableWatermark
	images             map[uint]store.MaterialImageRow
	packageWM          [store.CatalogSourceCount]store.MaterialTableWatermark
	packages           [store.CatalogSourceCount]map[uint]store.MaterialCatalogPackageRow
	detailWM           store.MaterialTableWatermark
	details            map[uint]store.MaterialBenchmarkPointRow
	logoWM             store.MaterialTableWatermark
	logos              map[uint]store.MaterialModelLogoRow
	tokenizerWM        store.MaterialTableWatermark
	tokenizers         map[uint]store.MaterialBenchmarkRunRow
	batchWM            store.MaterialBatchWatermark
	batchFiles         map[string]store.MaterialBatchFileRow
	batchSegmentWM     store.MaterialBatchWatermark
	batchSegments      map[batchSegmentKey]store.MaterialBatchResultSegmentRow
	unresolvedPrefixes map[string]struct{}
	knownKeys          map[string]bool
	knownPaths         map[string]bool
}

func countNewMaterialIDs[K comparable, V any](rows []V, existing map[K]V, keyOf func(V) K) int64 {
	var n int64
	for _, row := range rows {
		if _, ok := existing[keyOf(row)]; !ok {
			n++
		}
	}
	return n
}

// readMaterialDeltaNamed reads only rows inserted or updated since snap's
// watermarks (plus any previously unresolved tokenizer prefixes) and returns
// every consumer path and digest those newly observed rows name. It checks
// live partial-index counts (counting only newly seen keys so 60s lookback
// rows already in snap are never double-counted) and rowid anchors per table
// so un-timestamped backfills, in-place TakeOverBatchFileDigest updates, and
// SQLite rowid reuse fall back to a paginated read of only the affected table
// before deletion.
func readMaterialDeltaNamed(ctx context.Context, tx materialIncrementalWantedSource, snap materialDeltaSnapshot) (map[string]bool, error) {
	counts, err := readMaterialTableCounts(ctx, tx)
	if err != nil {
		return nil, err
	}
	named := map[string]bool{}
	imageDir, _ := memberdata.ClassDir(MaterialOfflineImage)
	detailDir, _ := memberdata.ClassDir(MaterialBenchmarkDetail)
	logoDir, _ := memberdata.ClassDir(MaterialModelLogo)
	batchDir, _ := memberdata.ClassDir(MaterialBatchFile)

	if counts.Images > 0 {
		images, _, err := offlineImageMaterialRowsSince(ctx, tx, snap.imageWM)
		if err != nil {
			return nil, err
		}
		newlySeen := countNewMaterialIDs(images, snap.images, func(r store.MaterialImageRow) uint { return r.ID })
		if counts.Images > int64(len(snap.images))+newlySeen {
			images, _, err = offlineImageMaterialRowsSince(ctx, tx, store.MaterialTableWatermark{})
			if err != nil {
				return nil, err
			}
		}
		for _, row := range images {
			kept, _, faultyNamed := classifyOfflineImageRow(row.ID, row.OfflineBlobPath, row.OfflineBlobSHA256, row.OfflineBlobBytes)
			if faultyNamed != "" {
				named[path.Join(imageDir, faultyNamed)] = true
			}
			if kept {
				named[path.Join(imageDir, row.OfflineBlobPath)] = true
				named[row.OfflineBlobSHA256] = true
			}
		}
	}

	for src := store.CatalogSourceInferenceModel; src < store.CatalogSourceCount; src++ {
		if counts.CatalogPackages[src] == 0 {
			continue
		}
		rows, _, err := catalogPackageMaterialRowsSince(ctx, tx, src, snap.packageWM[src])
		if err != nil {
			return nil, err
		}
		newlySeen := countNewMaterialIDs(rows, snap.packages[src], func(r store.MaterialCatalogPackageRow) uint { return r.ID })
		if counts.CatalogPackages[src] > int64(len(snap.packages[src]))+newlySeen {
			rows, _, err = catalogPackageMaterialRowsSince(ctx, tx, src, store.MaterialTableWatermark{})
			if err != nil {
				return nil, err
			}
		}
		for _, row := range rows {
			digests, fault := classifyCatalogPackageRow(row)
			if fault != nil {
				continue
			}
			for _, d := range digests {
				named[d] = true
			}
		}
	}

	if counts.Details > 0 {
		details, _, err := benchmarkDetailMaterialRowsSince(ctx, tx, snap.detailWM)
		if err != nil {
			return nil, err
		}
		newlySeen := countNewMaterialIDs(details, snap.details, func(r store.MaterialBenchmarkPointRow) uint { return r.ID })
		if counts.Details > int64(len(snap.details))+newlySeen {
			details, _, err = benchmarkDetailMaterialRowsSince(ctx, tx, store.MaterialTableWatermark{})
			if err != nil {
				return nil, err
			}
		}
		for _, row := range details {
			name, digest, fault := classifyBenchmarkDetailRow(row.ID, row.RunID, row.Seq, row.DetailPath)
			if fault != nil {
				continue
			}
			named[path.Join(detailDir, name)] = true
			named[digest] = true
		}
	}

	if counts.Logos > 0 {
		logos, _, err := modelLogoMaterialRowsSince(ctx, tx, snap.logoWM)
		if err != nil {
			return nil, err
		}
		newlySeen := countNewMaterialIDs(logos, snap.logos, func(r store.MaterialModelLogoRow) uint { return r.ID })
		if counts.Logos > int64(len(snap.logos))+newlySeen {
			logos, _, err = modelLogoMaterialRowsSince(ctx, tx, store.MaterialTableWatermark{})
			if err != nil {
				return nil, err
			}
		}
		for _, row := range logos {
			name, digest, fault := classifyModelLogoRow(row.ID, row.LogoPath)
			if fault != nil {
				continue
			}
			named[path.Join(logoDir, name)] = true
			named[digest] = true
		}
	}

	prefixes := maps.Clone(snap.unresolvedPrefixes)
	if prefixes == nil {
		prefixes = map[string]struct{}{}
	}
	if counts.Tokenizers > 0 {
		runs, _, err := benchmarkTokenizerMaterialRowsSince(ctx, tx, snap.tokenizerWM)
		if err != nil {
			return nil, err
		}
		newlySeen := countNewMaterialIDs(runs, snap.tokenizers, func(r store.MaterialBenchmarkRunRow) uint { return r.ID })
		if counts.Tokenizers > int64(len(snap.tokenizers))+newlySeen {
			runs, _, err = benchmarkTokenizerMaterialRowsSince(ctx, tx, store.MaterialTableWatermark{})
			if err != nil {
				return nil, err
			}
		}
		for _, run := range runs {
			file, ok := benchrun.TokenizerFileRef(run.TokenizerRef)
			if !ok || !benchrun.ManagedTokenizerRef(file, run.LoadOrigin) {
				continue
			}
			name, ok := benchrun.ManagedTokenizerName(file)
			if !ok {
				continue
			}
			if prefix, ok := benchexec.TokenizerDigestPrefix(name); ok {
				prefixes[prefix] = struct{}{}
			}
		}
	}
	for prefix := range prefixes {
		digest, reason, err := resolveMaterialDigestPrefix(ctx, tx, prefix)
		if err != nil {
			return nil, err
		}
		if reason == "" && digest != "" {
			named[digest] = true
		}
	}

	if counts.BatchFiles > 0 {
		readWM := snap.batchWM
		if counts.BatchFilesWithoutDigest() != snap.batchWM.ZeroDigestCount || counts.BatchFilesTotal < snap.batchWM.TotalCount {
			readWM = store.MaterialBatchWatermark{}
		}
		files, _, fullRefresh, err := batchFileMaterialRowsSince(ctx, tx, readWM)
		if err != nil {
			return nil, err
		}
		if !fullRefresh {
			newlySeen := countNewMaterialIDs(files, snap.batchFiles, func(r store.MaterialBatchFileRow) string { return r.ID })
			if counts.BatchFiles > int64(len(snap.batchFiles))+newlySeen {
				files, _, _, err = batchFileMaterialRowsSince(ctx, tx, store.MaterialBatchWatermark{})
				if err != nil {
					return nil, err
				}
			}
		}
		for _, row := range files {
			if classifyBatchFileRow(row.ID) != nil {
				continue
			}
			named[path.Join(batchDir, row.ID)] = true
			named[row.SHA256] = true
		}
	}

	if counts.BatchResultSegments > 0 {
		segments, _, fullRefresh, err := batchResultSegmentMaterialRowsSince(ctx, tx, snap.batchSegmentWM)
		if err != nil {
			return nil, err
		}
		if !fullRefresh {
			newlySeen := countNewMaterialIDs(segments, snap.batchSegments, func(r store.MaterialBatchResultSegmentRow) batchSegmentKey {
				return batchSegmentKey{batchID: r.BatchID, seq: r.Seq}
			})
			if counts.BatchResultSegments > int64(len(snap.batchSegments))+newlySeen {
				segments, _, _, err = batchResultSegmentMaterialRowsSince(ctx, tx, store.MaterialBatchWatermark{})
				if err != nil {
					return nil, err
				}
			}
		}
		for _, seg := range segments {
			file, fault := classifyBatchResultSegmentRow(seg.BatchID, seg.Seq, seg.SHA256, seg.Bytes)
			if fault != nil {
				continue
			}
			named[path.Join(batchDir, file.ID)] = true
			named[file.SHA256] = true
		}
	}
	return named, nil
}
