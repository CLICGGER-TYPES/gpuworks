package store

import (
	"database/sql"
	"errors"
	"testing"

	"gorm.io/gorm"
)

func TestReplicatedReadOnlyPoolRefusesWritesAndAllowsReads(t *testing.T) {
	st := replicatedOnSQLite(t)
	raw, err := st.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	readDB, err := bindReplicated(&replicatedWriterPool{DB: raw, readOnly: true, guard: st.writerGuard})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.db.Exec("INSERT INTO things (n) VALUES (42)").Error; err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := readDB.Raw("SELECT count(*) FROM things").Scan(&count).Error; err != nil || count != 1 {
		t.Fatalf("read pool SELECT = %d, %v; want 1", count, err)
	}
	if err := readDB.Transaction(func(tx *gorm.DB) error {
		return tx.Raw("SELECT count(*) FROM things").Scan(&count).Error
	}, &sql.TxOptions{ReadOnly: true}); err != nil || count != 1 {
		t.Fatalf("read pool read-only tx = %d, %v; want 1", count, err)
	}
	if err := readDB.Exec("INSERT INTO things (n) VALUES (99)").Error; !errors.Is(err, errWriteNeedsTransaction) {
		t.Fatalf("read pool Exec = %v, want errWriteNeedsTransaction", err)
	}
	if err := readDB.Transaction(func(tx *gorm.DB) error {
		return tx.Exec("INSERT INTO things (n) VALUES (99)").Error
	}); !errors.Is(err, errWriteNeedsTransaction) {
		t.Fatalf("read pool write tx = %v, want errWriteNeedsTransaction", err)
	}
	var returned int
	if err := readDB.Raw("INSERT INTO things (n) VALUES (99) RETURNING n").Scan(&returned).Error; !errors.Is(err, errWriteNeedsTransaction) {
		t.Fatalf("read pool write Query = %v, want errWriteNeedsTransaction", err)
	}
}
