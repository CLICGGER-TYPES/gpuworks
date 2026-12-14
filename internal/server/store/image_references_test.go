package store

import (
	"fmt"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestImageReferenceCountsBatchesAndUsesIndexes(t *testing.T) {
	st, err := Open(memdb.DSN(t, "image_reference_counts"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	refs := make([]string, 0, 1200)
	for i := 0; i < 1200; i++ {
		refs = append(refs, fmt.Sprintf("example/batch:%d", i))
	}
	// One reference per batch of 500, plus an instance state on each side of
	// the "unfinished" line.
	for _, i := range []int{0, 600, 1199} {
		if err := st.db.Create(&Deployment{TenantID: DefaultTenantID, OwnerAccountID: 1, Name: fmt.Sprintf("d%d", i), State: "running", Image: refs[i]}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for state, ref := range map[string]string{
		proto.InstRunning:        refs[600],
		proto.InstStopped:        refs[1],
		proto.InstFailed:         refs[2],
		proto.InstPendingRemoval: refs[3],
	} {
		if err := st.db.Create(&Instance{TenantID: DefaultTenantID, UUID: "inst-" + state, State: state, Image: ref}).Error; err != nil {
			t.Fatal(err)
		}
	}
	counts, err := st.ImageReferenceCounts(refs)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{refs[0]: 1, refs[600]: 2, refs[1199]: 1}
	if len(counts) != len(want) {
		t.Fatalf("counts = %v, want %v", counts, want)
	}
	for ref, n := range want {
		if counts[ref] != n {
			t.Fatalf("counts = %v, want %v", counts, want)
		}
	}

	// Each step of the three counts is an index search, never a scan.
	imageReferencePlansSearch(t, st, platformImageReferenceScope(st.db), false)
}

func TestImageCatalogSimplifyMigrationIsIdempotent(t *testing.T) {
	st, err := Open(memdb.DSN(t, "image_catalog_simplify_migration"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.SetSetting("image_catalog_version", `"v2"`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := migrateImageCatalogSimplify(uncheckedDB(st.db)); err != nil {
			t.Fatal(err)
		}
	}
	if got := st.GetSetting("image_catalog_version"); got != "" {
		t.Fatalf("image_catalog_version = %q, want removed", got)
	}
	var indexes []string
	st.db.Raw("SELECT name FROM sqlite_master WHERE type = 'index' AND name IN ('idx_deployments_image','idx_instances_image') ORDER BY name").Scan(&indexes)
	if strings.Join(indexes, ",") != "idx_deployments_image,idx_instances_image" {
		t.Fatalf("indexes = %v", indexes)
	}
	var marker SchemaMigration
	if err := st.db.Where("name = ?", "image_catalog_simplify").First(&marker).Error; err != nil {
		t.Fatalf("migration marker: %v", err)
	}
}

func TestReconcilePreservesInstalledTemplateMirror(t *testing.T) {
	st, err := Open(memdb.DSN(t, "installed-template-pin"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	const canonical = "gpuworks/gpuworks-runner:old-r1"
	const mirror = "quay.io/" + canonical
	row, err := st.UpsertImage(&Image{ImageRef: canonical, Source: "official", Enabled: true, RegistrySources: `["` + mirror + `"]`})
	if err != nil {
		t.Fatal(err)
	}
	model := InferenceModel{ModelID: "org/held", Source: "upstream"}
	if err = st.DB().Create(&model).Error; err != nil {
		t.Fatal(err)
	}
	spec := InferenceSpecRow{ModelID: model.ID, Source: "upstream", Name: "old", Engine: "vllm", Image: mirror, WeightSources: "[]", GPUs: "{}"}
	if err = st.DB().Create(&spec).Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, _, err = st.ReconcileMissingOfficialImages(nil, "next"); err != nil {
			t.Fatal(err)
		}
		got, err := st.ResolveImageRef(mirror)
		if err != nil || got.ID != row.ID || got.AutoSelect != "manual" || !got.Enabled || got.Deprecated || got.ImageRef != canonical {
			t.Fatalf("retained row %+v: %v", got, err)
		}
	}
	if err = st.DB().Delete(&spec).Error; err != nil {
		t.Fatal(err)
	}
	if deleted, _, err := st.ReconcileMissingOfficialImages(nil, "later"); err != nil || deleted != 1 {
		t.Fatalf("dropped template: deleted %d: %v", deleted, err)
	}
}

func TestReconcileWithdrawnImagesWithAliasesAndMalformedSources(t *testing.T) {
	st, err := Open(memdb.DSN(t, "withdrawn-aliases"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	const repo = "gpuworks/gpuworks-runner:"
	model := InferenceModel{ModelID: "org/model", Source: "upstream"}
	if err := st.DB().Create(&model).Error; err != nil {
		t.Fatal(err)
	}
	for _, tag := range []string{"upstream", "user", "broken", "unused"} {
		img, err := st.UpsertImage(&Image{ImageRef: repo + tag, Enabled: true, Source: "official"})
		if err != nil {
			t.Fatal(err)
		}
		switch tag {
		case "broken":
			if err := st.DB().Model(img).Update("registry_sources", "{").Error; err != nil {
				t.Fatal(err)
			}
		case "upstream", "user":
			spec := InferenceSpecRow{ModelID: model.ID, Source: tag, Name: tag, Engine: "vllm", Image: "docker.io/" + repo + tag, WeightSources: "[]", GPUs: "{}"}
			if err := st.DB().Create(&spec).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	deleted, dep, err := st.ReconcileMissingOfficialImages(nil, "next")
	if err != nil || deleted != 1 || dep != 1 {
		t.Fatalf("deleted=%d deprecated=%d err=%v", deleted, dep, err)
	}
	for _, tag := range []string{"upstream", "user", "broken"} {
		got, err := st.ResolveImageRef("docker.io/" + repo + tag)
		if err != nil || got.Deprecated != (tag == "user") || (got.AutoSelect == "manual") != (tag == "upstream") {
			t.Fatalf("%s: %+v %v", tag, got, err)
		}
	}
	if _, err := st.ImageByRef(repo + "unused"); err != ErrNotFound {
		t.Fatalf("unused: %v", err)
	}
}

// A tenant's count of an image's references is its own deployments and
// unfinished instances, plus the models bound to the image, which are the
// platform's catalog: another tenant's deployments and instances are not in
// it (ADR 0099 decision 6). The platform's count holds every tenant's. Each
// of the three counts is an index search on the image; the tenant is a
// filter on the deployments and instances found.
func TestTenantImageReferenceCountsHoldOnlyTheTenantsOwn(t *testing.T) {
	st, err := Open(memdb.DSN(t, "tenant_image_reference_counts"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.db.Create(&Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	const shared, theirs = "example/shared:1", "example/theirs:1"
	image, err := st.UpsertImage(&Image{ImageRef: shared, Enabled: true, Source: "custom"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.db.Create(&Model{Source: "huggingface", SourceID: "acme/bound", Name: "bound", ImageID: image.ID}).Error; err != nil {
		t.Fatal(err)
	}
	for i, row := range []struct {
		tenant TenantID
		ref    string
	}{{DefaultTenantID, shared}, {DefaultTenantID, shared}, {2, shared}, {DefaultTenantID, theirs}} {
		if err := st.db.Create(&Deployment{TenantID: row.tenant, OwnerAccountID: 1, Name: fmt.Sprintf("d%d", i), State: "running", Image: row.ref}).Error; err != nil {
			t.Fatal(err)
		}
		if err := st.db.Create(&Instance{TenantID: row.tenant, UUID: fmt.Sprintf("inst-%d", i), State: proto.InstRunning, Image: row.ref}).Error; err != nil {
			t.Fatal(err)
		}
	}
	// A finished instance no longer uses its image, in any tenant.
	for i, state := range proto.InstanceFinishedStates() {
		if err := st.db.Create(&Instance{TenantID: 2, UUID: fmt.Sprintf("done-%d", i), State: state, Image: shared}).Error; err != nil {
			t.Fatal(err)
		}
	}
	refs := []string{shared, theirs}
	for name, c := range map[string]struct {
		count func([]string) (map[string]int, error)
		want  string
	}{
		"platform": {st.ImageReferenceCounts, "map[example/shared:1:7 example/theirs:1:2]"},
		"tenant 1": {st.InTenant(DefaultTenantID).ImageReferenceCounts, "map[example/shared:1:5 example/theirs:1:2]"},
		"tenant 2": {st.InTenant(2).ImageReferenceCounts, "map[example/shared:1:3]"},
	} {
		got, err := c.count(refs)
		if err != nil || fmt.Sprint(got) != c.want {
			t.Errorf("%s: counts = %v (%v), want %s", name, got, err, c.want)
		}
	}
	imageReferencePlansSearch(t, st, st.InTenant(2).imageReferenceScope(), true)
}

// imageReferencePlansSearch explains the three counts scope runs, as they
// run them, and fails on any step that is not an index search: no scan and
// no temporary B-tree for the grouping. A tenant's deployment and instance
// counts filter by the tenant.
func imageReferencePlansSearch(t *testing.T, st *Store, scope imageReferenceScope, tenant bool) {
	t.Helper()
	for kind, built := range imageReferenceQueries(scope, []string{"example/a:1", "example/b:1"}) {
		var rows []struct{}
		stmt := built.Session(&gorm.Session{DryRun: true}).Scan(&rows).Statement
		query := "EXPLAIN QUERY PLAN " + st.db.Dialector.Explain(stmt.SQL.String(), stmt.Vars...)
		if filtered := strings.Contains(query, "tenant_id"); tenant && kind < 2 && !filtered {
			t.Fatalf("%s does not filter by tenant", query)
		}
		var plan []struct {
			Detail string `gorm:"column:detail"`
		}
		if err := st.db.Raw(query).Scan(&plan).Error; err != nil {
			t.Fatal(err)
		}
		if len(plan) == 0 {
			t.Fatalf("%s has no plan", query)
		}
		for _, step := range plan {
			if !strings.HasPrefix(step.Detail, "SEARCH ") {
				t.Fatalf("%s\nplan step %q is not an index search", query, step.Detail)
			}
		}
	}
}
