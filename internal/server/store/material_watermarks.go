package store

import (
	"strings"
	"time"
)

// materialReadPageSize bounds one keyset-paginated read of material rows so a
// large cluster reads in bounded chunks over indexed keyset cursors instead of
// scanning whole tables in one query (ADR 0148 decision 4).
const materialReadPageSize = 500

// materialUpdatedAtLookback steps the incremental updated_at cursor back before
// the observed high-water timestamp so updates sharing the exact same timestamp
// (even for smaller primary keys) or written by a peer whose clock trails the
// writer of the high-water row are still caught without scanning the table.
const materialUpdatedAtLookback = 60 * time.Second

// MaterialTableWatermark records the highest primary key and stored update
// timestamp observed for one replicated table's material rows. Both fields are
// kept in memory only: MaxID catches newly inserted rows even when a writer's
// clock trails, and (MaxUpdatedAt, MaxUpdatedID) catches updates to existing
// rows without timestamp formatting drift across SQLite and dqlite drivers.
type MaterialTableWatermark struct {
	MaxID        uint
	MaxUpdatedAt string
	MaxUpdatedID uint
}

// zero reports whether no row has been observed for this table yet.
func (w MaterialTableWatermark) zero() bool {
	return w.MaxID == 0 && w.MaxUpdatedAt == "" && w.MaxUpdatedID == 0
}

func (w *MaterialTableWatermark) observe(id uint, updatedAt string) {
	if id > w.MaxID {
		w.MaxID = id
	}
	if updatedAt > w.MaxUpdatedAt || (updatedAt == w.MaxUpdatedAt && id > w.MaxUpdatedID) {
		w.MaxUpdatedAt = updatedAt
		w.MaxUpdatedID = id
	}
}

// materialLookbackCursor computes the initial updated_at cursor text stepped
// back by materialUpdatedAtLookback while preserving the exact stored layout
// (space vs 'T', fractional seconds, and timezone suffix) so SQLite's TEXT
// comparison matches the partial (updated_at, id) index. When stored is empty
// or unparseable, it returns stored unchanged so (updated_at, id) > (stored, 0)
// remains inclusive of all rows with updated_at >= stored.
func materialLookbackCursor(stored string) string {
	if stored == "" {
		return ""
	}
	layouts := []string{
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05Z07:00",
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
	}
	for _, layout := range layouts {
		t, err := time.Parse(layout, stored)
		if err != nil {
			continue
		}
		// Match whether stored carried an explicit fractional second or Z suffix
		// so byte-order formatting matches the table's stored text.
		outLayout := layout
		if strings.HasSuffix(stored, "Z") && strings.HasSuffix(layout, "-07:00") {
			continue
		}
		return t.Add(-materialUpdatedAtLookback).Format(outLayout)
	}
	return stored
}

// MaterialBatchWatermark records the highest SQLite rowid and anchor row
// identity observed for batch_files (which has a random string PK and no
// updated_at column) or batch_result_segments (composite PK (batch_id, seq),
// no updated_at column). Because SQLite tables without AUTOINCREMENT reuse a
// deleted highest rowid on the next INSERT, verifying the anchor at MaxRowID
// detects rowid reuse in O(1); TotalCount and ZeroDigestCount additionally
// detect in-place TakeOverBatchFileDigest updates on batch_files.
type MaterialBatchWatermark struct {
	MaxRowID        int64
	AnchorID        string
	AnchorBatchID   string
	AnchorSeq       int
	AnchorSHA256    string
	TotalCount      int64
	ZeroDigestCount int64
}

// CatalogPackageSource identifies one of the four replicated tables that hold
// catalog package references.
type CatalogPackageSource int

const (
	CatalogSourceInferenceModel CatalogPackageSource = iota
	CatalogSourceInferenceSpec
	CatalogSourceDeployment
	CatalogSourceInstance
	CatalogSourceCount
)

// Kind returns the stable human-facing table kind used in row faults.
func (s CatalogPackageSource) Kind() string {
	switch s {
	case CatalogSourceInferenceModel:
		return "inference model"
	case CatalogSourceInferenceSpec:
		return "inference spec"
	case CatalogSourceDeployment:
		return "deployment"
	case CatalogSourceInstance:
		return "instance"
	default:
		return ""
	}
}

type catalogPackageSourceSpec struct {
	kind         string
	table        string
	column       string
	crossTenants bool
}

var catalogPackageSourceSpecs = [CatalogSourceCount]catalogPackageSourceSpec{
	CatalogSourceInferenceModel: {kind: "inference model", table: "inference_models", column: "package_digest"},
	CatalogSourceInferenceSpec:  {kind: "inference spec", table: "inference_specs", column: "package_digest"},
	CatalogSourceDeployment:     {kind: "deployment", table: "deployments", column: "template_snapshot", crossTenants: true},
	CatalogSourceInstance:       {kind: "instance", table: "instances", column: "spec", crossTenants: true},
}

// MaterialTableCounts holds the live row counts of each material table's
// reference rows, read through the tables' indexes without scanning table
// pages. Comparing live counts against the incremental cache detects
// deletions, cleared references, and un-timestamped backfills per table so
// only the affected table is refreshed.
type MaterialTableCounts struct {
	Images              int64
	CatalogPackages     [CatalogSourceCount]int64
	Details             int64
	Logos               int64
	Tokenizers          int64
	BatchFiles          int64
	BatchFilesTotal     int64
	BatchResultSegments int64
}

// BatchFilesWithoutDigest returns the number of batch_files rows whose digest
// is still empty (legacy rows eligible for TakeOverBatchFileDigest).
func (c MaterialTableCounts) BatchFilesWithoutDigest() int64 {
	if c.BatchFilesTotal <= c.BatchFiles {
		return 0
	}
	return c.BatchFilesTotal - c.BatchFiles
}

// MaterialImageRow is one image row read for material derivation.
type MaterialImageRow struct {
	ID                uint
	OfflineBlobPath   string
	OfflineBlobSHA256 string
	OfflineBlobBytes  int64
	UpdatedText       string
}

// MaterialCatalogPackageRow is one parsed catalog package reference row.
type MaterialCatalogPackageRow struct {
	ID          uint
	Kind        string
	Digests     []string
	Unreadable  bool
	UpdatedText string
}

// MaterialBenchmarkPointRow is one benchmark detail row read for material
// derivation.
type MaterialBenchmarkPointRow struct {
	ID          uint
	RunID       uint
	Seq         int
	DetailPath  string
	UpdatedText string
}

// MaterialModelLogoRow is one model logo row read for material derivation.
type MaterialModelLogoRow struct {
	ID          uint
	LogoPath    string
	UpdatedText string
}

// MaterialBenchmarkRunRow is one benchmark tokenizer row read for material
// derivation.
type MaterialBenchmarkRunRow struct {
	ID           uint
	LoadOrigin   string
	TokenizerRef string
	UpdatedText  string
}

// MaterialBatchFileRow is one batch file digest row read for material
// derivation.
type MaterialBatchFileRow struct {
	RowID  int64
	ID     string
	SHA256 string
	Bytes  int64
}

// MaterialBatchResultSegmentRow is one replicated partial-result segment row
// read for material derivation (ADR 0120 decision 1.4).
type MaterialBatchResultSegmentRow struct {
	RowID   int64
	BatchID string
	Seq     int
	SHA256  string
	Bytes   int64
}
