package marketplace

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

type catalogCopies struct {
	*store.Store
	local []marketstate.CommunityCurrent
}

func (s catalogCopies) CommunityCopies(context.Context) ([]marketstate.CommunityCurrent, error) {
	return s.local, nil
}

type catalogInventory struct {
	deployment.CommunityInventory
	cards []chipmatch.GPU
}

func (i *catalogInventory) CatalogGPUs(context.Context) ([]chipmatch.GPU, error) { return i.cards, nil }

func checkCatalogError(t *testing.T, err error, want string) {
	t.Helper()
	var e *messages.ProductError
	if !errors.As(err, &e) || e.Code() != want {
		t.Fatalf("want %s, got %v", want, err)
	}
}

func TestCommunityCatalogPage(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, ":memory:")
	s := testService(t, db)
	loadCatalog(t, s)
	inv := &catalogInventory{cards: []chipmatch.GPU{{Name: "NVIDIA H20", Vendor: "nvidia", CC: 9}}}
	copies := &catalogCopies{Store: db}
	p := NewPreviews(s, copies, inv)
	access := dto.CommunityCatalogAccess{Nodes: true}
	read := func(q dto.CommunityCatalogQuery) dto.CommunityCatalogPage {
		t.Helper()
		page, err := p.CatalogPage(ctx, q, access)
		check(t, err)
		return page
	}
	q := dto.CommunityCatalogQuery{Limit: 1, Source: "community", Q: "Qwen", Engine: "vLLM", GPU: "H20", CompatibleOnly: true}
	first := read(q)
	if !slices.Equal(first.Engines, []string{"callable", "vllm"}) {
		t.Fatalf("engine choices must include other sources and pages: %v", first.Engines)
	}
	if first.Total != 2 || len(first.Items) != 1 || first.Items[0].PlanID != "P1" || first.Items[0].GPUMatch.State != "match" || first.Items[0].InstallState != "not_imported" || first.NextCursor == nil || !first.LastVerifiedAt.Equal(testNow) {
		t.Fatalf("first: %+v", first)
	}
	next := q
	next.Cursor, next.IndexRevision = *first.NextCursor, first.IndexRevision
	last := read(next)
	a, b := first.Items[0], last.Items[0]
	if got := read(dto.CommunityCatalogQuery{Limit: 100, ModelKey: a.ModelKey, Source: "community"}); got.Total != 2 {
		t.Fatalf("related plans lost a publisher: %+v", got)
	}
	if got := read(dto.CommunityCatalogQuery{Limit: 100, ModelKey: "qwen"}); got.Total != 0 {
		t.Fatalf("partial key matched: %+v", got)
	}
	if last.NextCursor != nil || b.PlanID != "P2" || b.PublisherID == a.PublisherID || b.SpecName != a.SpecName || b.ModelKey != a.ModelKey {
		t.Fatalf("second: %+v", last)
	}
	copies.local = []marketstate.CommunityCurrent{
		{HubID: a.Hub, PlanID: a.PlanID, PublisherID: a.PublisherID, ModelKey: a.ModelKey, CopyID: "A", ManifestSHA: a.ManifestSHA, ReleaseID: a.ReleaseID},
		{HubID: b.Hub, PlanID: b.PlanID, PublisherID: b.PublisherID, ModelKey: b.ModelKey, CopyID: "B", ManifestSHA: "older", ReleaseID: "older"},
		{HubID: "elsewhere", PlanID: b.PlanID, CopyID: "C"},
	}
	if row := read(q).Items[0]; row.InstallState != "imported" || row.Local.CopyID != "A" {
		t.Fatalf("same: %+v", row)
	}
	if row := read(next).Items[0]; row.InstallState != "update_available" || row.Local.CopyID != "B" {
		t.Fatalf("update: %+v", row)
	}
	for _, change := range []func(*dto.CommunityCatalogQuery){
		func(x *dto.CommunityCatalogQuery) { x.Q = "another" },
		func(x *dto.CommunityCatalogQuery) { x.ModelKey = a.ModelKey },
		func(x *dto.CommunityCatalogQuery) { x.Cursor = "garbage" },
		func(x *dto.CommunityCatalogQuery) { x.Limit = 0 },
		func(x *dto.CommunityCatalogQuery) { x.IndexRevision = 0 },
	} {
		bad := next
		change(&bad)
		_, err := p.CatalogPage(ctx, bad, access)
		checkCatalogError(t, err, "LIST_PAGE_INVALID")
	}
	bad := next
	bad.IndexRevision++
	_, err := p.CatalogPage(ctx, bad, access)
	checkCatalogError(t, err, messages.ErrorCommunityCatalogChanged)
	inv.cards = nil
	_, err = p.CatalogPage(ctx, next, access)
	checkCatalogError(t, err, messages.ErrorCommunityCatalogChanged)
	if got := read(q); got.Total != 0 || got.Items == nil {
		t.Fatal("compatible filter included unknown hardware or returned null items")
	}
	q.CompatibleOnly = false
	if read(q).Items[0].GPUMatch.State != "unknown" {
		t.Fatal("filter fabricated inventory")
	}
	inv.cards = []chipmatch.GPU{{Name: "NVIDIA A100", Vendor: "nvidia", CC: 8}}
	if read(q).Items[0].GPUMatch.State != "mismatch" {
		t.Fatal("mismatch hidden")
	}
	inv.cards = []chipmatch.GPU{{Name: "Lab Accelerator", Vendor: "nvidia", CC: 9}}
	detected := dto.CommunityCatalogQuery{Limit: 20, GPU: "Lab Accelerator"}
	if got := read(detected); got.Total != 1 || got.Items[0].GPUMatch.State != "match" {
		t.Fatalf("visible chip outside planning catalog: %+v", got)
	}
	access.Nodes = false
	if got := read(detected); got.Total != 0 || !slices.Equal(got.Engines, first.Engines) {
		t.Fatalf("hidden chip or missing engine choices on an empty page: %+v", got)
	}
	if read(q).Items[0].GPUMatch.State != "unknown" {
		t.Fatal("inventory leaked")
	}
	if read(dto.CommunityCatalogQuery{Limit: 20, Source: "official"}).Total != 2 {
		t.Fatal("official plans")
	}
	for _, f := range []dto.CommunityCatalogQuery{{Limit: 10, Source: "community", GPU: "A100"}, {Limit: 10, Source: "community", Engine: "callable"}, {Limit: 10, Q: "not-present"}} {
		if read(f).Total != 0 {
			t.Fatalf("filter ignored: %+v", f)
		}
	}
	s.now = func() time.Time { return testNow.Add(40 * 24 * time.Hour) }
	q.Limit = 10
	expired := read(q)
	if !expired.Expired || expired.Items[1].InstallState != "unknown" || !expired.LastVerifiedAt.Equal(testNow) {
		t.Fatal("stale catalog offered an update")
	}
	_, err = p.PlanDetail(ctx, b.CommunityRelease, access)
	checkCatalogError(t, err, messages.ErrorCommunityExpired)
}

func TestCatalogPageNavigation(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, ":memory:")
	s := testService(t, db)
	loadCatalog(t, s)
	p := NewPreviews(s, db, nil)
	q := dto.CommunityCatalogQuery{Limit: 1, Q: "qwen"}
	read := func() dto.CommunityCatalogPage {
		t.Helper()
		page, err := p.CatalogPage(ctx, q, dto.CommunityCatalogAccess{})
		check(t, err)
		return page
	}
	first := read()
	if first.Page != 1 || first.Total != 3 || first.PreviousCursor != nil || first.NextCursor == nil || first.LastCursor == nil {
		t.Fatalf("first page: %+v", first)
	}
	q.IndexRevision, q.Cursor = first.IndexRevision, *first.LastCursor
	last := read()
	if last.Page != 3 || last.LastCursor != nil || last.NextCursor != nil || last.PreviousCursor == nil || *last.PreviousCursor != *first.NextCursor {
		t.Fatalf("last page: %+v", last)
	}
	q.Cursor = *last.PreviousCursor
	middle := read()
	if middle.Page != 2 || middle.PreviousCursor != nil || middle.NextCursor == nil || *middle.NextCursor != *first.LastCursor {
		t.Fatalf("second page: %+v", middle)
	}
	q = dto.CommunityCatalogQuery{Limit: 2, Q: "qwen"}
	first = read()
	q.IndexRevision, q.Cursor = first.IndexRevision, *first.LastCursor
	if got := read(); got.Page != 2 || len(got.Items) != 1 || got.Items[0].PlanID != last.Items[0].PlanID {
		t.Fatalf("partial final page: %+v", got)
	}
}

func TestCatalogSearchAcrossFieldsAndDevices(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, ":memory:")
	s := testService(t, db)
	loadCatalog(t, s)
	p := NewPreviews(s, db, nil)
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"  VLLM\tQwEn   BF16 ", 3},
		{"P2 qwen tensor-notes", 1},
		{"qwen 5090", 1},
		{"rtx  5090 QWEN", 1},
		{"Qwen GeForce RTX 5090", 1},
		{"qwen NVIDIA H20", 3},
		{"qwen H200", 1},
		{"qwen K100", 0},
		{"qwen 5090 callable", 0},
	} {
		page, err := p.CatalogPage(ctx, dto.CommunityCatalogQuery{Q: tc.query, Limit: 10}, dto.CommunityCatalogAccess{})
		check(t, err)
		legacy, err := s.Browse(ctx, "flitai", tc.query, nil)
		check(t, err)
		if page.Total != tc.want || len(page.Items) != tc.want || len(legacy.Plans) != tc.want {
			t.Fatalf("%q: page=%d legacy=%d want=%d", tc.query, page.Total, len(legacy.Plans), tc.want)
		}
		for i, row := range page.Items {
			if row.PlanID != legacy.Plans[i].PlanID || row.GPUMatch.State != "unknown" {
				t.Fatalf("%q: inconsistent plan or invented inventory: %+v", tc.query, row)
			}
		}
	}
	q := dto.CommunityCatalogQuery{Q: "qwen", GPU: "5090", Limit: 10}
	page, err := p.CatalogPage(ctx, q, dto.CommunityCatalogAccess{})
	check(t, err)
	if page.Total != 1 || page.Items[0].Source != "official" {
		t.Fatal("GPU filter missed the generic CC plan")
	}
	q.CompatibleOnly = true
	page, err = p.CatalogPage(ctx, q, dto.CommunityCatalogAccess{})
	check(t, err)
	if page.Total != 0 {
		t.Fatal("planning hardware was counted as cluster inventory")
	}
	plan := Plan{ModelKey: "qwen", TitleEN: "H200", GPUs: chipmatch.Predicate{Vendor: "nvidia", CC: ">=8.0"},
		Quantization: "bf16", Unsupported: []ic.UnsupportedGPU{{GPUs: ic.GPUSelector{Vendor: "nvidia", Name: "H200"}}}}
	if parseCatalogSearch("qwen H200").matches(plan) || !parseCatalogSearch("qwen H20").matches(plan) {
		t.Fatal("GPU search ignored an exclusion or confused H20 with H200")
	}
}

func TestCommunityPlanningGPU(t *testing.T) {
	for _, tc := range []struct {
		name string
		gpus chipmatch.Predicate
		want bool
	}{
		{"ZZZ-missing-chip-123", chipmatch.Predicate{Vendor: "nvidia"}, false},
		{"ZZZ-missing-chip-123", chipmatch.Predicate{Vendor: "nvidia", Name: "ZZZ-missing-chip-123"}, true},
		{"ZZZ-missing-chip-123", chipmatch.Predicate{Vendor: "nvidia", CC: ">=8.0"}, false},
		{"RTX 5090", chipmatch.Predicate{Vendor: "nvidia"}, true},
		{"H20", chipmatch.Predicate{Vendor: "nvidia", CC: ">=9.0"}, true},
		{"H20", chipmatch.Predicate{Vendor: "nvidia", CC: ">=10.0"}, false},
		{"H20", chipmatch.Predicate{Vendor: "amd"}, false},
		{"MI300X", chipmatch.Predicate{Vendor: "amd", ArchID: "gfx942"}, true},
		{"MI300X", chipmatch.Predicate{Vendor: "amd", ArchID: "gfx90a"}, false},
	} {
		device, known := catalogDevice(tc.name)
		p := Plan{SpecName: "generic", GPUs: tc.gpus}
		if got := p.matchesPlanningGPU(tc.name, device, known); got != tc.want {
			t.Errorf("%q %+v: got %v, want %v", tc.name, tc.gpus, got, tc.want)
		}
	}
}

func TestCommunityCatalogExclusions(t *testing.T) {
	plan := Plan{SpecName: "spec", Quantization: "BF16", GPUs: chipmatch.Predicate{Vendor: "nvidia", Name: "H20"}, Unsupported: []ic.UnsupportedGPU{{Quantization: "BF16", GPUs: ic.GPUSelector{Vendor: "nvidia", CC: ">=9.0"}, Reason: "unsupported"}}}
	gpu := chipmatch.GPU{Name: "NVIDIA H20", Vendor: "nvidia", CC: 9}
	if plan.hardwareMatch(gpu) != "mismatch" {
		t.Fatal("native exclusion ignored")
	}
	gpu.CC = 0
	if plan.hardwareMatch(gpu) != "unknown" {
		t.Fatal("missing veto data treated as compatible")
	}
	plan.Quantization = "FP8"
	if plan.hardwareMatch(gpu) != "match" {
		t.Fatal("unrelated quantization vetoed")
	}
	plan.GPUs.CC = ">=8.0"
	if plan.hardwareMatch(gpu) != "unknown" {
		t.Fatal("missing compute capability")
	}
	gpu.CC = 9
	if plan.hardwareMatch(gpu) != "match" {
		t.Fatal("complete hardware should match")
	}
}
