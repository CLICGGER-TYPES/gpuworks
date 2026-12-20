package store

import (
	"errors"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

func TestCommunityReleasePinsMigration(t *testing.T) {
	_, db := databaseThrough(t, 332)
	m := migrationByName(t, "community_release_pins")
	if m.Version != 333 {
		t.Fatal(m.Version)
	}
	indexes := []string{"idx_community_stage_release", "idx_deployment_origin_release", "idx_private_origin_release"}
	assertIndexes := func(want int64) {
		t.Helper()
		var n int64
		if err := db.Table("sqlite_master").Where("type = 'index' AND name IN ?", indexes).Count(&n).Error; err != nil || n != want {
			t.Fatalf("pin indexes = %d, want %d: %v", n, want, err)
		}
	}
	assertIndexes(0)
	fail := m
	fail.Apply = func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			t.Fatal(err)
		}
		return errors.New("injected before marking indexes")
	}
	if migrateDB(db, []migration{fail}) == nil {
		t.Fatal("migration did not propagate the failure")
	}
	assertIndexes(0)
	for range 2 {
		if err := migrateDB(db, []migration{m}); err != nil {
			t.Fatal(err)
		}
		assertIndexes(3)
	}
}

func TestCommunityReleaseDigestMigration(t *testing.T) {
	_, db := databaseThrough(t, 331)
	m := migrationByName(t, "community_release_bindings")
	if m.Version != 332 {
		t.Fatal(m.Version)
	}
	assert := func(applied bool) {
		t.Helper()
		var n int64
		if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&n).Error; err != nil || (n == 1) != applied || db.Migrator().HasTable("community_release_digests") != applied {
			t.Fatalf("migration marker %d applied %v: %v", n, applied, err)
		}
	}
	assert(false)
	fail := m
	fail.Apply = func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			t.Fatal(err)
		}
		if !tx.Migrator().HasTable("community_release_digests") {
			t.Fatal("missing table")
		}
		return errors.New("injected before marking migration")
	}
	if migrateDB(db, []migration{fail}) == nil {
		t.Fatal("fault not propagated")
	}
	assert(false)
	for range 2 {
		if err := migrateDB(db, []migration{m}); err != nil {
			t.Fatal(err)
		}
		assert(true)
	}
	if err := m.Apply(db); err != nil {
		t.Fatal(err)
	}
}

func TestCommunityReleaseBindingBackfill(t *testing.T) {
	_, db := databaseThrough(t, 331)
	model := InferenceModel{ModelID: "org/old", Source: CommunitySpecSource}
	for _, name := range []string{"first", "second"} {
		model.Specs = append(model.Specs, InferenceSpecRow{Source: CommunitySpecSource, Name: name, Image: "org/image", WeightSources: "[]", GPUs: "{}"})
	}
	if err := db.Create(&model).Error; err != nil {
		t.Fatal(err)
	}
	// The old uniqueness constraint covered a single copy only.
	for _, name := range []string{"first", "second"} {
		c := CommunityCopy{CopyID: name, HubID: "hub", PlanID: name, PublisherKind: "individual", PublisherID: "author", TemplateID: model.ID}
		if err := db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
		r := CommunityRelease{CopyID: name, ReleaseID: "same", ManifestSHA: name, Manifest: []byte("signed"), LocalSpecName: name, TemplateID: model.ID}
		if err := db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
	}
	m := migrationByName(t, "community_release_bindings")
	if migrateDB(db, []migration{m}) == nil || db.Migrator().HasTable("community_release_digests") {
		t.Fatal("accepted ambiguous historical releases or left a partial migration")
	}
	if err := db.Model(&CommunityCopy{}).Where("copy_id = ?", "second").Update("hub_id", "another").Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	var rows []CommunityReleaseDigest
	if err := db.Order("hub_id").Find(&rows).Error; err != nil || len(rows) != 2 ||
		rows[0] != (CommunityReleaseDigest{"another", "same", "second"}) ||
		rows[1] != (CommunityReleaseDigest{"hub", "same", "first"}) {
		t.Fatalf("lost existing releases: %+v %v", rows, err)
	}
}

func TestCommunityStreamCompareAndSwap(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	ctx := t.Context()
	now := time.Now().UTC()
	head := marketstate.Stream{HubID: "hub", Stream: "keys", Revision: 2, Digest: "hash", SignedBytes: []byte("signed"), VerifiedAt: now, ExpiresAt: now.Add(time.Hour)}
	if err := s.AcceptCommunityMaterial(ctx, "hub", nil, &head, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.AcceptCommunityMaterial(ctx, "hub", nil, nil, nil); !errors.Is(err, ErrCommunityConflict) {
		t.Fatal("accepted stale snapshot", err)
	}
	seen, err := s.CommunityStreams(ctx, "hub")
	if err != nil || len(seen) != 1 {
		t.Fatal(err)
	}
	next := head
	next.Revision--
	if err := s.AcceptCommunityMaterial(ctx, "hub", seen, &next, nil); !errors.Is(err, ErrCommunityConflict) {
		t.Fatal("rollback accepted", err)
	}
	next.Revision++
	next.Digest = "different"
	if err := s.AcceptCommunityMaterial(ctx, "hub", seen, &next, nil); !errors.Is(err, ErrCommunityConflict) {
		t.Fatal("fork accepted", err)
	}
	pin := marketstate.Binding{HubID: "hub", ReleaseID: "release", ManifestSHA: "one"}
	if err := s.AcceptCommunityMaterial(ctx, "hub", seen, nil, []marketstate.Binding{pin}); err != nil {
		t.Fatal(err)
	}
	pin.ManifestSHA = "two"
	head.Revision++
	if err := s.AcceptCommunityMaterial(ctx, "hub", seen, &head, []marketstate.Binding{{HubID: "hub", ReleaseID: "second", ManifestSHA: "hash"}, pin}); !errors.Is(err, ErrCommunityConflict) {
		t.Fatal(err)
	}
	var n int64
	if err := s.DB().Model(&CommunityReleaseDigest{}).Count(&n).Error; err != nil || n != 1 {
		t.Fatalf("partial write: %d %v", n, err)
	}
	if err := s.AcceptCommunityMaterial(ctx, "hub", seen, &head, nil); err != nil {
		t.Fatal("advancing after conflict", err)
	}
}

func TestCommunityStreamCheckpoints(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	ctx, now := t.Context(), time.Now().UTC()
	var seen []marketstate.Stream
	for _, stream := range []string{"keys", "revocations", "index"} {
		row := marketstate.Stream{HubID: "hub", Stream: stream, Revision: 1, Digest: stream,
			SignedBytes: []byte(stream), VerifiedAt: now, ExpiresAt: now.Add(time.Hour)}
		if err := s.AcceptCommunityMaterial(ctx, "hub", seen, &row, nil); err != nil {
			t.Fatal(err)
		}
		var err error
		if seen, err = s.CommunityStreams(ctx, "hub"); err != nil {
			t.Fatal(err)
		}
	}
	// Fail on an UPSERT or any rewrite of the signed bytes or validity.
	for _, sql := range []string{
		"CREATE TABLE checkpoint_log (stream TEXT)",
		"CREATE TRIGGER no_insert BEFORE INSERT ON community_sync BEGIN SELECT RAISE(ABORT,'insert'); END",
		"CREATE TRIGGER no_blob BEFORE UPDATE OF signed_bytes,revision,digest,expires_at ON community_sync BEGIN SELECT RAISE(ABORT,'rewrite'); END",
		"CREATE TRIGGER stamp AFTER UPDATE OF verified_at ON community_sync BEGIN INSERT INTO checkpoint_log VALUES(new.stream); END",
	} {
		if err := s.DB().Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	for minute := 1; minute <= 10; minute++ {
		at := now.Add(time.Duration(minute) * time.Minute)
		if err := s.RecheckCommunityStreams(ctx, "hub", seen, at); err != nil {
			t.Fatal(err)
		}
		var n int64
		if err := s.DB().Table("checkpoint_log").Count(&n).Error; err != nil || n != int64(3*(minute/5)) {
			t.Fatalf("minute %d, updates %d: %v", minute, n, err)
		}
	}
	for _, at := range []time.Time{now, now.Add(10 * time.Minute)} {
		if err := s.RecheckCommunityStreams(ctx, "hub", seen, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RecheckCommunityStreams(ctx, "hub", seen, now.Add(time.Hour)); !errors.Is(err, ErrCommunityConflict) {
		t.Fatal("updated an expired stream", err)
	}
	seen[1].Digest = "raced"
	if err := s.RecheckCommunityStreams(ctx, "hub", seen, now.Add(15*time.Minute)); !errors.Is(err, ErrCommunityConflict) {
		t.Fatal("updated a stale snapshot", err)
	}
	rows, err := s.CommunityStreams(ctx, "hub")
	if err != nil || len(rows) != 3 {
		t.Fatal(err)
	}
	for _, row := range rows {
		if !row.VerifiedAt.Equal(now.Add(10*time.Minute)) || !row.ExpiresAt.Equal(now.Add(time.Hour)) || string(row.SignedBytes) != row.Stream {
			t.Fatalf("unexpected checkpoint %+v", row)
		}
	}
}
