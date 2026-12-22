package store

import (
	"errors"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
)

func TestSharedModelRemovalTargetMigration(t *testing.T) {
	s := newTestStore(t)
	file := ModelFile{ModelID: 1, StorageID: 1, Path: "weights", State: "present"}
	if err := s.db.Create(&file).Error; err != nil {
		t.Fatal(err)
	}
	m := migrationByName(t, "shared_model_removal_target")
	if m.Version != 334 {
		t.Fatalf("removal migration version = %d, want 334", m.Version)
	}
	if err := dropColumns(s.db, "model_files", "removal_node_id", "removal_mount"); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Exec("DELETE FROM schema_migrations WHERE version = ?", m.Version).Error; err != nil {
		t.Fatal(err)
	}
	injected := errors.New("after adding columns")
	failing := m
	failing.Apply = func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		return injected
	}
	if err := applyMigration(s.db, failing); !errors.Is(err, injected) {
		t.Fatalf("failing migration: %v", err)
	}
	for _, column := range []string{"RemovalNodeID", "RemovalMount"} {
		if s.db.Migrator().HasColumn(&ModelFile{}, column) {
			t.Fatalf("rollback kept %s", column)
		}
	}
	for range 2 {
		if err := migrateDB(s.db, []migration{m}); err != nil {
			t.Fatal(err)
		}
	}
	var marker SchemaMigration
	if err := s.db.First(&marker, m.Version).Error; err != nil || marker.Name != m.Name {
		t.Fatalf("migration marker: %+v %v", marker, err)
	}
	got, err := s.ModelFileByID(file.ID)
	if err != nil || got.Path != file.Path || got.State != file.State || got.RemovalNodeID != 0 || got.RemovalMount != "" {
		t.Fatalf("legacy row: %+v %v", got, err)
	}
}

func TestSharedModelRemovalKeepsWriterInNodeDeleteSet(t *testing.T) {
	s := newTestStore(t)
	writer, err := s.RegisterNode("pending-writer", HashToken("writer"), "pending-writer")
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.RegisterNode("other-node", HashToken("other"), "other-node")
	if err != nil {
		t.Fatal(err)
	}
	file := ModelFile{ModelID: 1, StorageID: 1, State: proto.MFDeleting, Path: "weights",
		RemovalNodeID: writer.ID, RemovalMount: "writer-mount", TransferID: "pending-removal"}
	if err := s.db.Create(&file).Error; err != nil {
		t.Fatal(err)
	}
	results, err := s.DeleteNodes([]string{writer.UUID, other.UUID})
	if err != nil || len(results) != 2 {
		t.Fatalf("delete nodes: %+v %v", results, err)
	}
	if results[0].UUID != writer.UUID || !errors.Is(results[0].Err, ErrCacheDeletionPending) ||
		results[1].UUID != other.UUID || results[1].Err != nil {
		t.Fatalf("delete results: %+v", results)
	}
	if _, err := s.NodeByID(writer.ID); err != nil {
		t.Fatalf("writer was removed: %v", err)
	}
	if _, err := s.NodeByID(other.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unrelated node was kept: %v", err)
	}
	row, err := s.ModelFileByID(file.ID)
	if err != nil || row.RemovalNodeID != writer.ID || row.TransferID != file.TransferID || row.State != proto.MFDeleting {
		t.Fatalf("pending operation was changed: %+v %v", row, err)
	}
}
