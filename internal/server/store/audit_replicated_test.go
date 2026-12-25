package store

import (
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// A replicated store keeps no audit events yet. The audited writes work on it
// as they did before; TestAuditedWritesOnDqlite is the same on its real
// database.
func TestAuditedWritesOnAReplicatedStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	st, err := Open(path, bus.New())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	verifyAuditedWritesWithoutAudit(t, replicatedOver(t, path))
}

// verifyAuditedWritesWithoutAudit makes each write of a priority class on st,
// a store that keeps no audit events, and checks that it takes effect.
func verifyAuditedWritesWithoutAudit(t *testing.T, st *Store) {
	t.Helper()
	sub := st.Bus.Subscribe(16, priorityClassEvent)
	defer sub.Close()
	a := testAudit()
	a.Mark = &AuditMark{}
	text := "Gold"
	for _, w := range []struct {
		name  string
		write func() error
	}{
		{"create", func() error { return st.CreatePriorityClass(a, &PriorityClass{Name: "gold", Value: 30}) }},
		{"update", func() error {
			_, err := st.UpdatePriorityClass(a, "gold", PriorityClassUpdate{DisplayName: &text})
			return err
		}},
		{"default", func() error { return st.SetDefaultPriorityClass(a, "high") }},
		{"delete", func() error { return st.DeletePriorityClass(a, "gold") }},
	} {
		generation := st.PriorityClassGeneration()
		if err := w.write(); err != nil {
			t.Fatalf("%s: %v", w.name, err)
		}
		if got := st.PriorityClassGeneration(); got != generation+1 {
			t.Errorf("%s moved the generation from %d to %d", w.name, generation, got)
		}
		select {
		case <-sub.C():
		default:
			t.Errorf("%s published nothing", w.name)
		}
	}
	if _, there := classNames(t, st)["gold"]; there {
		t.Error("the deleted class is still there")
	}
	if a.Mark.Recorded() || a.Mark.Unchanged() || st.db.Migrator().HasTable("audit_events") {
		t.Error("a store without audit events recorded something")
	}
}
