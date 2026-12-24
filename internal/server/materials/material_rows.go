//go:build linux && dqlite

package materials

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/batch"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// The replicated rows the material code checks enter it here, and only here
// (budget material_row_reads_outside_rows). Each reader splits its rows by
// ADR 0095 decision 12 before anyone judges a member:
//
//   - A conclusion drawn from the row alone (its shape, a digest that is not
//     one, a name that is not a plain file name) is the same on every member.
//     Closing one member cannot repair it, and closing all of them turns one
//     bad row into an outage of the whole cluster. Such a row is a
//     MaterialRowFault: it is left out of the material and reported, and it
//     is never an error.
//   - What remains is compared with this member's own bytes, data directory
//     or a source's published manifest by the inventory, the receiver and the
//     readiness proof. Those conclusions are about this member and stay
//     verdicts (decision 3).
//
// A new class adds its reader here and says which of its checks look at the
// row alone; the material code then gets only rows that passed them, so it
// has no way to close a member on one.

// RowSource is where the readers below read: the store, or one
// read-only snapshot of it in which the wanted set is derived
// (materialmodel.MaterialReadTx, ADR 0148 decision 4).
type RowSource interface {
	OfflineImageBlobRows(context.Context) ([]materialmodel.ImageRow, error)
	CompleteCatalogPackageReferences(context.Context) (materialmodel.CatalogPackageReferences, error)
	BenchmarkDetailRows(context.Context) ([]materialmodel.BenchmarkPointRow, error)
	ModelLogoRows(context.Context) ([]materialmodel.ModelRow, error)
	BenchmarkTokenizerRows(context.Context) ([]materialmodel.BenchmarkRunRow, error)
	BatchFileDigestsAcrossTenants(context.Context) ([]materialmodel.BatchFileDigest, error)
	BatchResultSegmentRows(context.Context) ([]materialmodel.BatchResultSegmentRow, error)
	CatalogOriginalRows(context.Context) ([]materialmodel.CatalogOriginalRow, error)
}

// IncrementalRowSource extends RowSource with indexed
// keyset-paginated watermark reads and partial-index row counts used by the
// incremental wanted-set cache (ADR 0148 decision 4).
type IncrementalRowSource interface {
	RowSource
	MaterialTableCounts(context.Context) (materialmodel.MaterialTableCounts, error)
	OfflineImageBlobRowsSince(context.Context, materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialImageRow, materialmodel.MaterialTableWatermark, error)
	CatalogPackageRowsSince(context.Context, materialmodel.CatalogPackageSource, materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialCatalogPackageRow, materialmodel.MaterialTableWatermark, error)
	BenchmarkDetailRowsSince(context.Context, materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialBenchmarkPointRow, materialmodel.MaterialTableWatermark, error)
	ModelLogoRowsSince(context.Context, materialmodel.MaterialTableWatermark) ([]materialmodel.ModelLogoRow, materialmodel.MaterialTableWatermark, error)
	BenchmarkTokenizerRowsSince(context.Context, materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialBenchmarkRunRow, materialmodel.MaterialTableWatermark, error)
	BatchFileRowsSince(context.Context, materialmodel.MaterialBatchWatermark) ([]materialmodel.MaterialBatchFileRow, materialmodel.MaterialBatchWatermark, bool, error)
	BatchResultSegmentRowsSince(context.Context, materialmodel.MaterialBatchWatermark) ([]materialmodel.MaterialBatchResultSegmentRow, materialmodel.MaterialBatchWatermark, bool, error)
}

var (
	_ RowSource            = (materialmodel.Repo)(nil)
	_ RowSource            = (materialmodel.ReadTx)(nil)
	_ IncrementalRowSource = (materialmodel.Repo)(nil)
	_ IncrementalRowSource = (materialmodel.ReadTx)(nil)
)

// MaterialRowFault is one replicated row the material code leaves out
// because of what the row alone says. It names the row, never its value.
type MaterialRowFault struct {
	Class MaterialClass
	// Row is the row's table and id, such as "image 12".
	Row string
	// Reason says what is wrong with it, in words that hold on every member.
	Reason string
}

func (f MaterialRowFault) String() string { return fmt.Sprintf("%s %s: %s", f.Class, f.Row, f.Reason) }

// plainMaterialName reports a name that is one file in its directory.
func plainMaterialName(name string) bool {
	return name != "" && name != "." && name != ".." && filepath.Base(name) == name && !strings.ContainsAny(name, "/\\\x00")
}

// MaterialReferenceShapeFault says what is wrong with the shape of a stored
// file reference, or "" when nothing is: a plain file name, or a clean
// absolute path whose last element is one. Which directory an absolute path
// names, this member's or another member's, is not the row's alone to say
// and is checked against this member's data directory later.
func MaterialReferenceShapeFault(ref string) string {
	switch {
	case ref == "" || filepath.Clean(ref) != ref || strings.ContainsAny(ref, "\\\x00"):
		return "the reference is not in clean form"
	case filepath.IsAbs(ref) && !plainMaterialName(filepath.Base(ref)):
		return "the reference does not end in a plain file name"
	case !filepath.IsAbs(ref) && !plainMaterialName(ref):
		return "the reference is not a plain file name"
	}
	return ""
}

// offlineImageMaterialRows lists the images that carry an offline blob whose
// row names a plain file and a valid digest and size.
func offlineImageMaterialRows(ctx context.Context, st RowSource) ([]materialmodel.ImageRow, []MaterialRowFault, error) {
	kept, faults, _, err := offlineImageMaterialRowsNaming(ctx, st)
	return kept, faults, err
}

// offlineImageMaterialRowsNaming is offlineImageMaterialRows that also
// answers the plain file names the rows it leaves out still name: no
// cleanup removes a file any row names, wrong as the row may be (ADR 0148
// decision 4).
func offlineImageMaterialRowsNaming(ctx context.Context, st RowSource) ([]materialmodel.ImageRow, []MaterialRowFault, []string, error) {
	rows, err := st.OfflineImageBlobRows(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	kept := rows[:0]
	var faults []MaterialRowFault
	var named []string
	for _, image := range rows {
		row := fmt.Sprintf("image %d", image.ID)
		switch {
		case !plainMaterialName(image.OfflineBlobPath):
			faults = append(faults, MaterialRowFault{Class: MaterialOfflineImage, Row: row, Reason: "offline_blob_path is not a plain file name"})
		case !ValidDigest(image.OfflineBlobSHA256) || image.OfflineBlobBytes <= 0:
			faults = append(faults, MaterialRowFault{Class: MaterialOfflineImage, Row: row, Reason: "the row has no valid offline blob digest and size"})
			named = append(named, image.OfflineBlobPath)
		default:
			kept = append(kept, image)
		}
	}
	return kept, faults, named, nil
}

// CatalogPackageDigests lists the catalog packages the rows
// reference; a row whose reference cannot be read is left out whole
// (materialmodel.CatalogPackageReferences).
func CatalogPackageDigests(ctx context.Context, st RowSource) ([]string, []MaterialRowFault, error) {
	references, err := st.CompleteCatalogPackageReferences(ctx)
	if err != nil {
		return nil, nil, err
	}
	var faults []MaterialRowFault
	for _, row := range references.Unreadable {
		faults = append(faults, MaterialRowFault{Class: MaterialCatalogPackage, Row: fmt.Sprintf("%s %d", row.Kind, row.ID),
			Reason: "the package reference is not valid JSON or not a SHA-256"})
	}
	return references.Digests, faults, nil
}

// benchmarkDetailMaterialRows lists the benchmark points whose detail
// reference resolves, with DetailPath set to the name it resolves to in this
// member's artifact directory, whichever member's path the row names. A
// reference that does not resolve is a row fault (ADR 0118 decision 13, ADR
// 0095 decision 18).
func benchmarkDetailMaterialRows(ctx context.Context, st RowSource) ([]materialmodel.BenchmarkPointRow, []MaterialRowFault, error) {
	rows, err := st.BenchmarkDetailRows(ctx)
	if err != nil {
		return nil, nil, err
	}
	kept := rows[:0]
	var faults []MaterialRowFault
	for _, point := range rows {
		name, ok := benchexec.DetailReferenceName(point.DetailPath, point.RunID, point.Seq)
		if !ok {
			faults = append(faults, MaterialRowFault{Class: MaterialBenchmarkDetail, Row: fmt.Sprintf("benchmark point %d of run %d", point.ID, point.RunID), Reason: "the reference is not this point's detail file"})
			continue
		}
		point.DetailPath = name
		kept = append(kept, point)
	}
	return kept, faults, nil
}

// modelLogoMaterialRows lists the models whose logo reference has the shape
// the writer stores (MaterialReferenceShapeFault).
func modelLogoMaterialRows(ctx context.Context, st RowSource) ([]materialmodel.ModelRow, []MaterialRowFault, error) {
	rows, err := st.ModelLogoRows(ctx)
	if err != nil {
		return nil, nil, err
	}
	kept := rows[:0]
	var faults []MaterialRowFault
	for _, model := range rows {
		if reason := MaterialReferenceShapeFault(model.LogoPath); reason != "" {
			faults = append(faults, MaterialRowFault{Class: MaterialModelLogo, Row: fmt.Sprintf("model %d", model.ID), Reason: reason})
			continue
		}
		kept = append(kept, model)
	}
	return kept, faults, nil
}

// benchmarkTokenizerMaterialRows lists the benchmark runs that name a
// tokenizer. Which of them are material, and which are bad rows to report,
// benchrun decides from the row alone (ADR 0095 decisions 9 and 10).
func benchmarkTokenizerMaterialRows(ctx context.Context, st RowSource) ([]materialmodel.BenchmarkRunRow, error) {
	return st.BenchmarkTokenizerRows(ctx)
}

// batchFileMaterialDigests lists the batch files whose digest is recorded
// and whose id is a plain file name, the name its bytes are kept under. The
// server records a digest only after hashing the bytes and the store refuses
// any other value, so the id is the only part of the row to check.
func batchFileMaterialDigests(ctx context.Context, st RowSource) ([]materialmodel.BatchFileDigest, []MaterialRowFault, error) {
	rows, err := st.BatchFileDigestsAcrossTenants(ctx)
	if err != nil {
		return nil, nil, err
	}
	kept := rows[:0]
	var faults []MaterialRowFault
	for _, file := range rows {
		if !plainMaterialName(file.ID) {
			faults = append(faults, MaterialRowFault{Class: MaterialBatchFile, Row: "batch file " + strconv.Quote(file.ID), Reason: "the id is not a plain file name"})
			continue
		}
		kept = append(kept, file)
	}
	return kept, faults, nil
}

// batchResultSegmentDigests lists the replicated partial-result segments of
// unfinished batches as batch-file material (ADR 0120 decision 1.4). A row
// with an invalid digest or non-positive size is a row fault and never closes
// a member.
func batchResultSegmentDigests(ctx context.Context, st RowSource) ([]materialmodel.BatchFileDigest, []MaterialRowFault, error) {
	rows, err := st.BatchResultSegmentRows(ctx)
	if err != nil {
		return nil, nil, err
	}
	out := make([]materialmodel.BatchFileDigest, 0, len(rows))
	var faults []MaterialRowFault
	for _, seg := range rows {
		file, fault := classifyBatchResultSegmentRow(seg.BatchID, seg.Seq, seg.SHA256, seg.Bytes)
		if fault != nil {
			faults = append(faults, *fault)
			continue
		}
		out = append(out, file)
	}
	return out, faults, nil
}

// catalogOriginalDigests lists, sorted, the digests of the marketplace files
// the releases were installed from. Every derivation reads all of them: there
// is one row per installed release, and a release never changes its file.
func catalogOriginalDigests(ctx context.Context, st RowSource) ([]string, []MaterialRowFault, error) {
	rows, err := st.CatalogOriginalRows(ctx)
	if err != nil {
		return nil, nil, err
	}
	var kept []string
	var faults []MaterialRowFault
	for _, row := range rows {
		digest, ok := strings.CutPrefix(row.ReceivedFileSHA, "sha256:")
		if !ok || !ValidDigest(digest) {
			faults = append(faults, MaterialRowFault{Class: MaterialCatalogOriginal, Row: fmt.Sprintf("community release %d", row.ID),
				Reason: "the row has no valid received file digest"})
			continue
		}
		kept = append(kept, digest)
	}
	slices.Sort(kept)
	return kept, faults, nil
}

// Incremental and paginated row readers below are the single gateway through
// which MaterialWantedCache reads replicated rows (budget
// material_row_reads_outside_rows). Each applies the exact same row-alone
// fault classification as the full-slice readers above.

func readMaterialTableCounts(ctx context.Context, st IncrementalRowSource) (materialmodel.MaterialTableCounts, error) {
	return st.MaterialTableCounts(ctx)
}

func offlineImageMaterialRowsSince(ctx context.Context, st IncrementalRowSource, wm materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialImageRow, materialmodel.MaterialTableWatermark, error) {
	return st.OfflineImageBlobRowsSince(ctx, wm)
}

func catalogPackageMaterialRowsSince(ctx context.Context, st IncrementalRowSource, source materialmodel.CatalogPackageSource, wm materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialCatalogPackageRow, materialmodel.MaterialTableWatermark, error) {
	return st.CatalogPackageRowsSince(ctx, source, wm)
}

func benchmarkDetailMaterialRowsSince(ctx context.Context, st IncrementalRowSource, wm materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialBenchmarkPointRow, materialmodel.MaterialTableWatermark, error) {
	return st.BenchmarkDetailRowsSince(ctx, wm)
}

func modelLogoMaterialRowsSince(ctx context.Context, st IncrementalRowSource, wm materialmodel.MaterialTableWatermark) ([]materialmodel.ModelLogoRow, materialmodel.MaterialTableWatermark, error) {
	return st.ModelLogoRowsSince(ctx, wm)
}

func benchmarkTokenizerMaterialRowsSince(ctx context.Context, st IncrementalRowSource, wm materialmodel.MaterialTableWatermark) ([]materialmodel.MaterialBenchmarkRunRow, materialmodel.MaterialTableWatermark, error) {
	return st.BenchmarkTokenizerRowsSince(ctx, wm)
}

func batchFileMaterialRowsSince(ctx context.Context, st IncrementalRowSource, wm materialmodel.MaterialBatchWatermark) ([]materialmodel.MaterialBatchFileRow, materialmodel.MaterialBatchWatermark, bool, error) {
	return st.BatchFileRowsSince(ctx, wm)
}

func batchResultSegmentMaterialRowsSince(ctx context.Context, st IncrementalRowSource, wm materialmodel.MaterialBatchWatermark) ([]materialmodel.MaterialBatchResultSegmentRow, materialmodel.MaterialBatchWatermark, bool, error) {
	return st.BatchResultSegmentRowsSince(ctx, wm)
}

// classifyOfflineImageRow splits one image row into either a kept image, a row
// fault (optionally still naming a plain file cleanup must not remove).
func classifyOfflineImageRow(id uint, blobPath, digest string, size int64) (kept bool, fault *MaterialRowFault, named string) {
	row := fmt.Sprintf("image %d", id)
	switch {
	case !plainMaterialName(blobPath):
		return false, &MaterialRowFault{Class: MaterialOfflineImage, Row: row, Reason: "offline_blob_path is not a plain file name"}, ""
	case !ValidDigest(digest) || size <= 0:
		return false, &MaterialRowFault{Class: MaterialOfflineImage, Row: row, Reason: "the row has no valid offline blob digest and size"}, blobPath
	default:
		return true, nil, ""
	}
}

// classifyCatalogPackageRow converts one parsed catalog package row into its
// digests or a row fault.
func classifyCatalogPackageRow(row materialmodel.MaterialCatalogPackageRow) (digests []string, fault *MaterialRowFault) {
	if row.Unreadable {
		return nil, &MaterialRowFault{
			Class:  MaterialCatalogPackage,
			Row:    fmt.Sprintf("%s %d", row.Kind, row.ID),
			Reason: "the package reference is not valid JSON or not a SHA-256",
		}
	}
	return row.Digests, nil
}

// classifyBenchmarkDetailRow resolves one benchmark detail row into its detail
// file name and published digest, or a row fault.
func classifyBenchmarkDetailRow(id, runID uint, seq int, detailPath string) (name, digest string, fault *MaterialRowFault) {
	resolved, ok := benchexec.DetailReferenceName(detailPath, runID, seq)
	if !ok {
		return "", "", &MaterialRowFault{
			Class:  MaterialBenchmarkDetail,
			Row:    fmt.Sprintf("benchmark point %d of run %d", id, runID),
			Reason: "the reference is not this point's detail file",
		}
	}
	d, ok := publishedDetailDigest(resolved)
	if !ok {
		return "", "", &MaterialRowFault{
			Class:  MaterialBenchmarkDetail,
			Row:    fmt.Sprintf("benchmark point %d of run %d", id, runID),
			Reason: "the detail file has a fixed name without its digest",
		}
	}
	return resolved, d, nil
}

// classifyModelLogoRow validates one model logo row into its file base name
// and content digest, or a row fault.
func classifyModelLogoRow(id uint, logoPath string) (name, digest string, fault *MaterialRowFault) {
	if reason := MaterialReferenceShapeFault(logoPath); reason != "" {
		return "", "", &MaterialRowFault{Class: MaterialModelLogo, Row: fmt.Sprintf("model %d", id), Reason: reason}
	}
	base := filepath.Base(logoPath)
	d, ok := materialmodel.ModelLogoDigest(base)
	if !ok {
		return "", "", &MaterialRowFault{Class: MaterialModelLogo, Row: fmt.Sprintf("model %d", id), Reason: "the logo is not named by its content"}
	}
	return base, d, nil
}

// classifyBatchFileRow validates one batch file digest row.
func classifyBatchFileRow(id string) *MaterialRowFault {
	if !plainMaterialName(id) {
		return &MaterialRowFault{Class: MaterialBatchFile, Row: "batch file " + strconv.Quote(id), Reason: "the id is not a plain file name"}
	}
	return nil
}

// classifyBatchResultSegmentRow validates one replicated partial-result
// segment row as batch-file material (ADR 0120 decision 1.4).
func classifyBatchResultSegmentRow(batchID string, seq int, digest string, size int64) (materialmodel.BatchFileDigest, *MaterialRowFault) {
	if !ValidDigest(digest) || size <= 0 {
		return materialmodel.BatchFileDigest{}, &MaterialRowFault{
			Class:  MaterialBatchFile,
			Row:    fmt.Sprintf("batch result segment %s#%d", batchID, seq),
			Reason: "the row has no valid segment digest and size",
		}
	}
	return materialmodel.BatchFileDigest{ID: batch.SegmentFileName(digest), SHA256: digest, Bytes: size}, nil
}
