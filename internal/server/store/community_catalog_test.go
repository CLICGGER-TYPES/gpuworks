package store

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/extpkg/compat"
)

func TestCommunityCatalogUpgradeAndRollback(t *testing.T) {
	_, db := databaseThrough(t, 334)
	legacy := InferenceModel{ModelID: "org/old", Source: "user", Specs: []InferenceSpecRow{
		{Source: "user", Name: "original", Image: "user:original", WeightSources: "[]", GPUs: "{}"},
	}}
	if err := db.Create(&legacy).Error; err != nil {
		t.Fatal(err)
	}
	m := migrationByName(t, "community_catalog")
	if m.Version != 336 {
		t.Fatal(m.Version)
	}
	tables := []string{"community_copies", "community_releases", "community_sync", "private_origins", "deployment_origins", "community_operations"}
	check := func(applied bool) {
		t.Helper()
		for _, name := range tables {
			if db.Migrator().HasTable(name) != applied {
				t.Fatalf("table %s, applied %v", name, applied)
			}
		}
		var n int64
		if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&n).Error; err != nil || (n == 1) != applied {
			t.Fatalf("marker %d, %v", n, err)
		}
		var row InferenceSpecRow
		if err := db.First(&row, legacy.Specs[0].ID).Error; err != nil || row.ModelID != legacy.ID || row.Name != "original" || row.Source != "user" || row.Image != "user:original" {
			t.Fatalf("changed old spec: %+v %v", row, err)
		}
	}
	check(false)
	failing := m
	fault := errors.New("injected after DDL")
	failing.Apply = func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		if !tx.Migrator().HasTable("community_releases") {
			t.Fatal("missing inside transaction")
		}
		return fault
	}
	if err := migrateDB(db, []migration{failing}); err == nil {
		t.Fatal("expected migration failure")
	}
	check(false)
	for range 2 {
		if err := migrateDB(db, []migration{m}); err != nil {
			t.Fatal(err)
		}
		check(true)
	}
	if err := addCommunityCatalog(db); err != nil {
		t.Fatal(err)
	}
	check(true)
}

func communityInput(plan, release string) VerifiedCommunitySpec {
	return VerifiedCommunitySpec{
		HubID: "flitai", PlanID: plan, ReleaseID: release, Version: release, PublisherID: "author-" + plan, PublisherKind: "individual",
		ManifestSHA: "manifest-" + release, ReceivedFileSHA: "file-" + release, PackageDigest: "package-" + release, Manifest: []byte("signed-" + release),
		Model: InferenceModel{ModelID: "Qwen/Qwen3-8B", DisplayTitle: "market", Source: "user", Specs: []InferenceSpecRow{
			{Name: "h20-bf16-vllm", Source: "user", Engine: "vllm", Quantization: "bf16", Image: "market:" + release, WeightSources: "[]", GPUs: `{"vendor":"nvidia"}`},
		}},
	}
}

func TestCommunityStageCollectionRespectsOtherTenants(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	in := communityInput("staged", "v1")
	in.DeploymentOnly = true
	rel, _, err := s.StoreCommunitySpec(in)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for tenant, expires := range map[TenantID]time.Time{1: now.Add(-time.Minute), 2: now.Add(time.Hour)} {
		op := CommunityOperation{TenantID: tenant, OwnerAccountID: 7, Operation: stageOperation,
			ObjectID: fmt.Sprint(rel.ID), IdempotencyKey: "same", Result: []byte("{}"),
			ConsumedAt: now.Add(-time.Hour), ExpiresAt: expires}
		if err := s.InTenant(tenant).mark(s.DB()).Create(&op).Error; err != nil {
			t.Fatal(err)
		}
	}
	assertRows := func(want int64) {
		t.Helper()
		for _, table := range []string{"community_copies", "community_releases", "community_operations", "inference_specs", "inference_models"} {
			var rows int64
			if err := s.DB().Table(table).Count(&rows).Error; err != nil || rows != want {
				t.Fatalf("%s has %d rows, want %d: %v", table, rows, want, err)
			}
		}
	}
	if err := s.PruneCommunityStages(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertRows(1)
	if err := s.InTenant(1).CancelCommunityStage(t.Context(), 7, "same"); err != nil {
		t.Fatal(err)
	}
	assertRows(1)
	if err := s.InTenant(2).CancelCommunityStage(t.Context(), 7, "same"); err != nil {
		t.Fatal(err)
	}
	assertRows(0)
}

func TestCommunityCatalogSharedModelAndProtection(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	const model = "qwen/qwen3-8b"
	upstream := func(key, tag string) InferenceModel {
		return InferenceModel{ModelID: key, DisplayTitle: "official", Source: "upstream", Specs: []InferenceSpecRow{
			{Name: "h20-bf16-vllm", Engine: "vllm", Quantization: "bf16", Image: tag, WeightSources: "[]", GPUs: "{}"},
		}}
	}
	sync := func(key, tag string) {
		t.Helper()
		if err := s.ReconcileInferenceCatalog([]InferenceModel{upstream(key, tag)}); err != nil {
			t.Fatal(err)
		}
	}
	read := func(n int) *InferenceModel {
		t.Helper()
		got, err := s.InferenceModelByModelID(model)
		if err != nil || len(got.Specs) != n {
			t.Fatalf("model %+v, %v", got, err)
		}
		return got
	}
	sync(model, "base:v1")
	parent := read(1)
	p1, p2 := communityInput("P1", "R12"), communityInput("P2", "R20")
	a, reused, err := s.StoreCommunitySpec(p1)
	if err != nil || reused {
		t.Fatalf("first import %v %v", err, reused)
	}
	b, _, err := s.StoreCommunitySpec(p2)
	if err != nil || a.TemplateID != parent.ID || b.TemplateID != parent.ID || a.LocalSpecName == b.LocalSpecName ||
		a.CopyID == b.CopyID || a.OriginalSpecName != b.OriginalSpecName {
		t.Fatalf("copies %+v %+v %v", a, b, err)
	}
	if got := read(3); got.Source != "upstream" || got.DisplayTitle != "official" {
		t.Fatal("shared metadata replaced")
	}
	if err := s.DB().Where("name = ? AND version = ?", communityCatalogMarker, compat.CoreMarkers()[communityCatalogMarker]).First(&PluginMarker{}).Error; err != nil {
		t.Fatal(err)
	}
	p1.ExpectedRevision = 1
	p1.ReceivedFileSHA = "different-packaging"
	repeat, again, err := s.StoreCommunitySpec(p1)
	if err != nil || !again || repeat.ID != a.ID || repeat.ReceivedFileSHA != a.ReceivedFileSHA {
		t.Fatalf("repacked %+v %v", repeat, err)
	}
	p1.ManifestSHA = "collision"
	if _, _, err := s.StoreCommunitySpec(p1); !errors.Is(err, ErrCommunityConflict) {
		t.Fatal("reused changed manifest", err)
	}
	next := communityInput("P2", "R21")
	if _, _, err := s.StoreCommunitySpec(next); !errors.Is(err, ErrCommunityConflict) {
		t.Fatal("stale revision", err)
	}
	next.ExpectedRevision = 1
	c, _, err := s.StoreCommunitySpec(next)
	if err != nil || c.CopyID != b.CopyID || c.LocalSpecName == b.LocalSpecName {
		t.Fatalf("upgrade %+v %v", c, err)
	}
	var old CommunityRelease
	if err := s.DB().First(&old, b.ID).Error; err != nil || !bytes.Equal(old.Manifest, b.Manifest) {
		t.Fatal("lost old release", err)
	}
	hijack := communityInput("test", "R").Model
	hijack.Specs[0].Name = a.LocalSpecName
	if err := s.ImportUserInferenceCatalog([]InferenceModel{hijack}, true); !errors.Is(err, ErrCommunityReadOnly) {
		t.Fatal("overwrite", err)
	}
	hijack.Specs[0].ModelID = parent.ID
	if err := s.UpsertInferenceSpec(&hijack.Specs[0]); !errors.Is(err, ErrCommunityReadOnly) {
		t.Fatal("upsert", err)
	}
	if _, err := s.DeleteUserInferenceSpec(model, b.LocalSpecName); !errors.Is(err, ErrCommunityReadOnly) {
		t.Fatal("delete", err)
	}
	sync(model, "base:v2")
	sync("other/model", "other:v1")
	got := read(3)
	if got.ID != parent.ID || got.Source != CommunitySpecSource {
		t.Fatal("lost shared parent")
	}
	for _, spec := range got.Specs {
		if spec.Source != CommunitySpecSource {
			t.Fatal("stale upstream spec", spec.Source)
		}
	}
	local := communityInput("local", "local").Model
	if err := s.ImportUserInferenceCatalog([]InferenceModel{local}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteUserInferenceTemplate(model); !errors.Is(err, ErrInferenceTemplateMixedSources) {
		t.Fatal("delete parent", err)
	}
	read(4)
	if deleted, err := s.DeleteUserInferenceSpec(model, "h20-bf16-vllm"); err != nil || deleted {
		t.Fatal("delete user spec", err)
	}
	sync(model, "base:v3")
	if got := read(4); got.ID != parent.ID || got.Source != "upstream" {
		t.Fatal("parent not reused")
	}
}

func TestCommunityModelAllowsIndependentOnlineUserSpec(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	in := communityInput("P1", "R12")
	managed, _, err := s.StoreCommunitySpec(in)
	if err != nil {
		t.Fatal(err)
	}
	other := communityInput("local", "user").Model
	other.DisplayTitle = "must not replace existing metadata"
	if err := s.ImportOnlineInferenceSpec([]InferenceModel{other}, false, "stable", "v2"); err != nil {
		t.Fatal(err)
	}
	got, err := s.InferenceModelByModelID(in.Model.ModelID)
	if err != nil || len(got.Specs) != 2 || got.DisplayTitle != in.Model.DisplayTitle {
		t.Fatalf("shared model %+v, %v", got, err)
	}
	byName := map[string]InferenceSpecRow{}
	for _, spec := range got.Specs {
		byName[spec.Name] = spec
	}
	if byName[managed.LocalSpecName].Source != CommunitySpecSource || byName[other.Specs[0].Name].Source != "user" {
		t.Fatalf("unexpected sources %+v", byName)
	}
}

func TestCommunityCatalogOriginScopeAndRollback(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	// Exercise the composite foreign keys independently of the connection's default.
	if err := s.DB().Exec("PRAGMA foreign_keys=ON").Error; err != nil {
		t.Fatal(err)
	}
	in := communityInput("P1", "R12")
	in.PublisherKind = "official"
	if _, _, err := s.StoreCommunitySpec(in); err == nil {
		t.Fatal("missing proof accepted")
	}
	in.OfficialProof = []byte("proof")
	in.ExpectedRevision = 1
	if _, _, err := s.StoreCommunitySpec(in); !errors.Is(err, ErrCommunityConflict) {
		t.Fatal(err)
	}
	if _, err := s.InferenceModelByModelID(in.Model.ModelID); !errors.Is(err, ErrNotFound) {
		t.Fatal("orphan model", err)
	}
	in.ExpectedRevision = 0
	r, _, err := s.StoreCommunitySpec(in)
	if err != nil || !bytes.Equal(r.OfficialProof, in.OfficialProof) {
		t.Fatal(err)
	}
	origin := PrivateOrigin{TenantID: 1, OwnerAccountID: 7, PrivateID: 8, LocalReleaseID: r.ID, ConfigSHA: "sha"}
	deploy := DeploymentOrigin{TenantID: 1, OwnerAccountID: 7, DeploymentID: 9, LocalReleaseID: r.ID, CopyID: r.CopyID, EffectiveConfigSHA: "sha", EffectiveParams: []byte("{}"), ArtifactRefs: []byte("[]")}
	if err := s.DB().Create(&origin).Error; err != nil {
		t.Fatal(err)
	}
	deploy.PrivateID = &origin.PrivateID
	if err := s.DB().Create(&deploy).Error; err != nil {
		t.Fatal(err)
	}
	foreign := deploy
	foreign.DeploymentID, foreign.OwnerAccountID = 10, 6
	if err := s.DB().Create(&foreign).Error; err == nil {
		t.Fatal("linked another owner's private spec")
	}
	next := communityInput("P1", "R13")
	next.PublisherKind, next.OfficialProof, next.ExpectedRevision = "official", []byte("new proof"), 1
	if _, _, err := s.StoreCommunitySpec(next); err != nil {
		t.Fatal(err)
	}
	got, err := s.InTenant(1).DeploymentOrigin(7, 9)
	if err != nil || got.LocalReleaseID != r.ID || got.CopyID != r.CopyID {
		t.Fatalf("upgrade changed deployed release %+v: %v", got, err)
	}
	for _, tc := range []struct {
		tenant TenantID
		owner  uint
		want   error
	}{{1, 7, nil}, {2, 7, ErrNotFound}, {1, 6, ErrNotFound}} {
		scope := s.InTenant(tc.tenant)
		private, deployed, err := scope.CommunityReferences(t.Context(), tc.owner, []uint{r.ID})
		if err != nil || tc.want == nil && (len(private) != 1 || private[0] != 8 || len(deployed) != 1 || deployed[0] != 9) ||
			tc.want != nil && len(private)+len(deployed) != 0 {
			t.Fatalf("unexpected impact %v %v %v", private, deployed, err)
		}
		if _, err := scope.PrivateOrigin(tc.owner, 8); !errors.Is(err, tc.want) {
			t.Fatal("private origin", err)
		}
		if _, err := scope.DeploymentOrigin(tc.owner, 9); !errors.Is(err, tc.want) {
			t.Fatal("deployment origin", err)
		}
	}
}

func TestCommunityOperationTicketAndBusinessKey(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	record := func(tenant TenantID, key, digest string) error {
		return s.DB().Create(&CommunityOperation{
			TenantID: tenant, OwnerAccountID: 7, Operation: "import", ObjectID: "p",
			IdempotencyKey: key, RequestSHA: "request", TicketHash: &digest, Result: []byte("{}"),
			ConsumedAt: time.Unix(1, 0), ExpiresAt: time.Unix(301, 0),
		}).Error
	}
	if err := record(1, "key", "ticket"); err != nil {
		t.Fatal(err)
	}
	if record(1, "other", "ticket") == nil || record(2, "key", "ticket") == nil {
		t.Fatal("ticket reuse accepted")
	}
	if record(1, "key", "fresh") == nil {
		t.Fatal("duplicate idempotency key")
	}
	if err := record(2, "key", "fresh"); err != nil {
		t.Fatal("different tenant", err)
	}
}
