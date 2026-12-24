package store

import (
	"testing"
)

// Only a store that keeps audit events counts a request without a report.
func TestUnreportedWritesAreCounted(t *testing.T) {
	on, off := newAuditStore(t), newTestStore(t)
	defer off.Close()
	for _, s := range []*Store{on, off, nil} {
		s.AuditUnreported(t.Context(), "PUT /tests", "r1")
	}
	if c, ok := on.AuditCounters(); !ok || c.Unreported != 1 || len(storedAudit(t, on)) != 0 {
		t.Errorf("counters = %+v, %v; %d events", c, ok, len(storedAudit(t, on)))
	}
	if _, ok := off.AuditCounters(); ok || off.KeepsAudit() || !on.KeepsAudit() {
		t.Error("a store without audit events has counters")
	}
}
