//go:build linux && dqlite

package app

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"gpuworks.ai/gpuworks/internal/benchrun"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// materialWantedGap is a file a row names that the derivation could not turn
// into a wanted item: a tokenizer whose digest prefix no member, or more than
// one file, answers, or whose class has no one place in the data directory.
// It is a gap of the whole cluster, reported, never a verdict on a member.
type materialWantedGap struct {
	Class  MaterialClass
	Path   string
	Reason string
}

// materialWanted is one derivation of the wanted set.
type materialWanted struct {
	// Items is sorted by class, then path, without repeats
	// (materialsync.Settle).
	Items []materialsync.Item
	// Faults are the rows left out for what the row alone says
	// (material_rows.go); they close nothing.
	Faults []MaterialRowFault
	// Gaps are the files no member could resolve (materialWantedGap).
	Gaps []materialWantedGap
	// Named are the paths, relative to the data directory, that rows left
	// out as faults still name: no cleanup removes them.
	Named []string
	// UnmanagedTokenizerRuns are the server-origin benchmark runs whose
	// tokenizer names a file that is not shaped like one a server keeps
	// (benchrun.ManagedTokenizerRef): not material, only reported.
	UnmanagedTokenizerRuns []uint
	// revision links a derivation produced by materialWantedCache to the
	// cache watermarks at that point, so sweep re-checks read only the delta
	// since then instead of re-deriving every table (ADR 0148 decision 4).
	revision uint64
}

// materialWantedSource is what the derivation reads: one read-only snapshot
// of the replicated database (store.MaterialReadTx), whose holder hints
// resolve a tokenizer's digest prefix.
type materialWantedSource interface {
	materialRowSource
	MaterialHoldersWithPrefix(ctx context.Context, prefix string) ([]store.MaterialHolder, error)
}

var _ materialWantedSource = (*store.MaterialReadTx)(nil)

// materialWantedAt derives the wanted set from the rows in tx. It is the one
// derivation the completion, the join baseline, status and backup share
// (ADR 0148 decisions 4 and 7). An error means no wanted set: a caller never
// takes it for an empty one.
func materialWantedAt(ctx context.Context, tx materialWantedSource) (materialWanted, error) {
	var result materialWanted
	add := func(class MaterialClass, key, name string, bytes int64) {
		dir, _ := memberdata.ClassDir(class)
		result.Items = append(result.Items, materialsync.Item{Class: class, Key: key, Path: path.Join(dir, name), Bytes: bytes})
	}

	images, faults, named, err := offlineImageMaterialRowsNaming(ctx, tx)
	if err != nil {
		return materialWanted{}, err
	}
	result.Faults = append(result.Faults, faults...)
	imageDir, _ := memberdata.ClassDir(MaterialOfflineImage)
	for _, name := range named {
		result.Named = append(result.Named, path.Join(imageDir, name))
	}
	for _, image := range images {
		add(MaterialOfflineImage, image.OfflineBlobSHA256, image.OfflineBlobPath, image.OfflineBlobBytes)
	}

	packages, faults, err := catalogPackageMaterialDigests(ctx, tx)
	if err != nil {
		return materialWanted{}, err
	}
	result.Faults = append(result.Faults, faults...)
	for _, digest := range packages {
		// Runtime assets travel inside their package.
		add(MaterialCatalogPackage, digest, digest, 0)
	}

	points, faults, err := benchmarkDetailMaterialRows(ctx, tx)
	if err != nil {
		return materialWanted{}, err
	}
	result.Faults = append(result.Faults, faults...)
	for _, point := range points {
		// benchmarkDetailMaterialRows resolved the reference to this point's
		// own file name, whichever member's directory it named (ADR 0118
		// decision 13); every member reads the file under its own by name.
		name := point.DetailPath
		digest, ok := publishedDetailDigest(name)
		if !ok {
			result.Faults = append(result.Faults, MaterialRowFault{Class: MaterialBenchmarkDetail,
				Row:    fmt.Sprintf("benchmark point %d of run %d", point.ID, point.RunID),
				Reason: "the detail file has a fixed name without its digest"})
			continue
		}
		add(MaterialBenchmarkDetail, digest, name, 0)
	}

	models, faults, err := modelLogoMaterialRows(ctx, tx)
	if err != nil {
		return materialWanted{}, err
	}
	result.Faults = append(result.Faults, faults...)
	for _, model := range models {
		name := filepath.Base(model.LogoPath)
		digest, ok := store.ModelLogoDigest(name)
		if !ok {
			result.Faults = append(result.Faults, MaterialRowFault{Class: MaterialModelLogo, Row: fmt.Sprintf("model %d", model.ID),
				Reason: "the logo is not named by its content"})
			continue
		}
		add(MaterialModelLogo, digest, name, 0)
	}

	runs, err := benchmarkTokenizerMaterialRows(ctx, tx)
	if err != nil {
		return materialWanted{}, err
	}
	if err := wantTokenizers(ctx, tx, runs, memberdata.ClassPaths(MaterialBenchmarkInput), &result); err != nil {
		return materialWanted{}, err
	}

	files, faults, err := batchFileMaterialDigests(ctx, tx)
	if err != nil {
		return materialWanted{}, err
	}
	result.Faults = append(result.Faults, faults...)
	for _, file := range files {
		add(MaterialBatchFile, file.SHA256, file.ID, file.Bytes)
	}
	segments, faults, err := batchResultSegmentDigests(ctx, tx)
	if err != nil {
		return materialWanted{}, err
	}
	result.Faults = append(result.Faults, faults...)
	for _, seg := range segments {
		add(MaterialBatchFile, seg.SHA256, seg.ID, seg.Bytes)
	}

	items, conflicts := materialsync.Settle(result.Items)
	result.Items = items
	for _, conflict := range conflicts {
		result.Faults = append(result.Faults, MaterialRowFault{Class: conflict.Class, Row: conflict.Path, Reason: "rows give the file different contents"})
	}
	return result, nil
}

// wantTokenizers adds to result the managed tokenizers runs name. A managed
// tokenizer lies in the directory of its class's one registered pattern
// (inputPaths); while the class has none or more than one, each is a gap
// (materialWantedGap), not a failed derivation, so the rest of the wanted
// set still completes and the holder routes still open (ADR 0148 decision
// 4).
func wantTokenizers(ctx context.Context, tx materialWantedSource, runs []store.BenchmarkRun, inputPaths []memberdata.Path, result *materialWanted) error {
	tokenizerDir, placed := "", len(inputPaths) == 1
	if placed {
		tokenizerDir = path.Dir(inputPaths[0].Name)
	}
	resolved := map[string]string{}
	for _, run := range runs {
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
		if _, done := resolved[name]; done {
			continue
		}
		resolved[name] = ""
		prefix, ok := benchexec.TokenizerDigestPrefix(name)
		if !ok {
			result.Faults = append(result.Faults, MaterialRowFault{Class: MaterialBenchmarkInput, Row: fmt.Sprintf("benchmark run %d", run.ID),
				Reason: "the tokenizer is not named by its content"})
			continue
		}
		if !placed {
			result.Gaps = append(result.Gaps, materialWantedGap{Class: MaterialBenchmarkInput, Path: name, Reason: "benchmark tokenizers have no one place in the data directory"})
			continue
		}
		digest, reason, err := resolveMaterialDigestPrefix(ctx, tx, prefix)
		if err != nil {
			return err
		}
		if reason != "" {
			result.Gaps = append(result.Gaps, materialWantedGap{Class: MaterialBenchmarkInput, Path: path.Join(tokenizerDir, name), Reason: reason})
			continue
		}
		resolved[name] = digest
		result.Items = append(result.Items, materialsync.Item{Class: MaterialBenchmarkInput, Key: digest, Path: path.Join(tokenizerDir, name)})
	}
	return nil
}

// publishedDetailDigest answers the digest a published detail file carries in
// its name (benchexec.IsPublishedDetailName).
func publishedDetailDigest(name string) (string, bool) {
	if !benchexec.IsPublishedDetailName(name) {
		return "", false
	}
	body := strings.TrimSuffix(name, ".jsonl.gz")
	return body[strings.LastIndexByte(body, '-')+1:], true
}

// resolveMaterialDigestPrefix answers the one digest the holder hints know
// that starts with prefix, or why there is none: no member holds such a
// file, or more than one file has the prefix.
func resolveMaterialDigestPrefix(ctx context.Context, tx materialWantedSource, prefix string) (digest, reason string, err error) {
	holders, err := tx.MaterialHoldersWithPrefix(ctx, prefix)
	if err != nil {
		return "", "", err
	}
	for _, holder := range holders {
		switch {
		case digest == "":
			digest = holder.Digest
		case holder.Digest != digest:
			return "", "more than one file has the tokenizer's digest prefix", nil
		}
	}
	if digest == "" {
		return "", "no member holds the tokenizer", nil
	}
	return digest, "", nil
}
