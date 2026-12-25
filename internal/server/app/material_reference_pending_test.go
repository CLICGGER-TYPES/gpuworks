//go:build linux && dqlite

package app

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materialsync"
)

// Material files the rows name and this member lacks are reported when they
// first appear, then at most once per materialPendingReportEvery while they
// last, with a count and one path (ADR 0148 decision 4).
func TestMaterialReferencesPendingIsReportedThrottled(t *testing.T) {
	var out bytes.Buffer
	a := &App{log: slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelInfo}))}
	base := time.Now()
	lines := func() int { return strings.Count(out.String(), "this member lacks material files the rows name") }

	a.materialReferencesPendingObserved(base, nil)
	if out.Len() != 0 {
		t.Fatalf("nothing pending was reported: %s", out.String())
	}
	a.materialReferencesPendingObserved(base, []string{"model-logos/b.jpg", "model-logos/a.png"})
	if lines() != 1 || !strings.Contains(out.String(), "level=WARN") || !strings.Contains(out.String(), "missing=2") || !strings.Contains(out.String(), "example=model-logos/a.png") {
		t.Fatalf("first pending pass was not reported with count and example: %s", out.String())
	}
	a.materialReferencesPendingObserved(base.Add(materialPendingReportEvery-time.Second), []string{"model-logos/a.png"})
	if lines() != 1 {
		t.Fatalf("pending was reported again within the period: %s", out.String())
	}
	a.materialReferencesPendingObserved(base.Add(materialPendingReportEvery), []string{"model-logos/a.png"})
	if lines() != 2 || !strings.Contains(out.String(), "missing_for=5m0s") {
		t.Fatalf("lasting pending was not reported after the period: %s", out.String())
	}
	a.materialReferencesPendingObserved(base.Add(materialPendingReportEvery+time.Minute), nil)
	if !strings.Contains(out.String(), "this member holds every material file the rows name again") {
		t.Fatalf("the end of a reported pending run was not reported: %s", out.String())
	}
	out.Reset()
	a.materialReferencesPendingObserved(base.Add(materialPendingReportEvery+2*time.Minute), []string{"model-logos/c.png"})
	if lines() != 1 || !strings.Contains(out.String(), "missing_for=0s") {
		t.Fatalf("a new pending run was not reported at once: %s", out.String())
	}
}

// Server-origin runs naming an unmanaged tokenizer file are reported with
// their count and the lowest run id when first seen, then at most once per
// period while they last, and their disappearance is reported once.
func TestUnmanagedTokenizerRunsAreReportedThrottled(t *testing.T) {
	var out bytes.Buffer
	a := &App{log: slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelInfo}))}
	base := time.Now()
	lines := func() int {
		return strings.Count(out.String(), "benchmark runs name a server tokenizer file that is not a managed upload or fetch")
	}

	a.unmanagedTokenizerRunsObserved(base, nil)
	if out.Len() != 0 {
		t.Fatalf("no unmanaged run was reported: %s", out.String())
	}
	a.unmanagedTokenizerRunsObserved(base, []uint{9, 4, 7})
	if lines() != 1 || !strings.Contains(out.String(), "level=WARN") || !strings.Contains(out.String(), "runs=3") || !strings.Contains(out.String(), "example_run_id=4") {
		t.Fatalf("first unmanaged pass was not reported with count and lowest run id: %s", out.String())
	}
	a.unmanagedTokenizerRunsObserved(base.Add(materialPendingReportEvery-time.Second), []uint{4})
	if lines() != 1 {
		t.Fatalf("unmanaged runs were reported again within the period: %s", out.String())
	}
	a.unmanagedTokenizerRunsObserved(base.Add(materialPendingReportEvery), []uint{4})
	if lines() != 2 || !strings.Contains(out.String(), "present_for=5m0s") {
		t.Fatalf("lasting unmanaged runs were not reported after the period: %s", out.String())
	}
	a.unmanagedTokenizerRunsObserved(base.Add(materialPendingReportEvery+time.Minute), nil)
	if !strings.Contains(out.String(), "no benchmark run names an unmanaged server tokenizer file any more") || !strings.Contains(out.String(), "level=INFO") {
		t.Fatalf("the end of the unmanaged runs was not reported: %s", out.String())
	}
	// The missing-file notice is a separate record: one does not
	// throttle or end the other.
	out.Reset()
	a.materialReferencesPendingObserved(base, []string{"model-logos/a.png"})
	a.unmanagedTokenizerRunsObserved(base.Add(materialPendingReportEvery+2*time.Minute), []uint{11})
	if lines() != 1 || !strings.Contains(out.String(), "this member lacks material files the rows name") {
		t.Fatalf("the two notices interfered: %s", out.String())
	}
}

// Other bytes at material paths are reported with their count and the first
// of them when first seen, then at most once per period while they last, and
// their end is reported once (ADR 0148 decision 8).
func TestMaterialConsumerDiffersAreReportedThrottled(t *testing.T) {
	var out bytes.Buffer
	a := &App{log: slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelInfo}))}
	base := time.Now()
	lines := func() int {
		return strings.Count(out.String(), "differ from the rows that name them")
	}
	differs := []materialMissing{{Item: materialsync.Item{Class: MaterialOfflineImage, Path: "images/x.tar"}, Err: errMaterialConsumerDiffers}}
	a.materialConsumerDiffersObserved(base, nil)
	if out.Len() != 0 {
		t.Fatalf("nothing differing was reported: %s", out.String())
	}
	a.materialConsumerDiffersObserved(base, differs)
	if lines() != 1 || !strings.Contains(out.String(), "level=WARN") || !strings.Contains(out.String(), "files=1") || !strings.Contains(out.String(), "path=images/x.tar") {
		t.Fatalf("the first pass with other bytes was not reported with its count and path: %s", out.String())
	}
	a.materialConsumerDiffersObserved(base.Add(materialPendingReportEvery-time.Second), differs)
	if lines() != 1 {
		t.Fatalf("other bytes were reported again within the period: %s", out.String())
	}
	a.materialConsumerDiffersObserved(base.Add(materialPendingReportEvery), differs)
	if lines() != 2 || !strings.Contains(out.String(), "differs_for=5m0s") {
		t.Fatalf("lasting other bytes were not reported after the period: %s", out.String())
	}
	a.materialConsumerDiffersObserved(base.Add(materialPendingReportEvery+time.Minute), nil)
	if !strings.Contains(out.String(), "match the rows that name them again") {
		t.Fatalf("the end of the other bytes was not reported: %s", out.String())
	}
}

// Files the rows name that resolve to no one content have their own line,
// with their count and the first of them and its reason, when first seen,
// then at most once per period while they last, and their end is reported
// once. They are not reported as files this member lacks (ADR 0148
// decision 4).
func TestMaterialWantedGapsAreReportedThrottledOnTheirOwnLine(t *testing.T) {
	var out bytes.Buffer
	a := &App{log: slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelInfo}))}
	base := time.Now()
	lines := func() int { return strings.Count(out.String(), "resolve to no one content;") }
	gaps := []materialWantedGap{{Class: MaterialBenchmarkInput, Path: "benchmark-artifacts/tokenizer-abcd1234.json", Reason: "no member holds the tokenizer"}}
	a.materialWantedGapsObserved(base, nil)
	if out.Len() != 0 {
		t.Fatalf("no gap was reported: %s", out.String())
	}
	a.materialWantedGapsObserved(base, gaps)
	if lines() != 1 || !strings.Contains(out.String(), "level=WARN") || !strings.Contains(out.String(), "files=1") ||
		!strings.Contains(out.String(), "example_path=benchmark-artifacts/tokenizer-abcd1234.json") || !strings.Contains(out.String(), `example_reason="no member holds the tokenizer"`) {
		t.Fatalf("the first pass with a gap was not reported with its count, path and reason: %s", out.String())
	}
	if strings.Contains(out.String(), "this member lacks material files") {
		t.Fatalf("a gap was reported as a file this member lacks: %s", out.String())
	}
	a.materialWantedGapsObserved(base.Add(materialPendingReportEvery-time.Second), gaps)
	if lines() != 1 {
		t.Fatalf("the gap was reported again within the period: %s", out.String())
	}
	a.materialWantedGapsObserved(base.Add(materialPendingReportEvery), gaps)
	if lines() != 2 || !strings.Contains(out.String(), "unresolved_for=5m0s") {
		t.Fatalf("a lasting gap was not reported after the period: %s", out.String())
	}
	a.materialWantedGapsObserved(base.Add(materialPendingReportEvery+time.Minute), nil)
	if !strings.Contains(out.String(), "resolves to one content again") {
		t.Fatalf("the end of the gap was not reported: %s", out.String())
	}
}
