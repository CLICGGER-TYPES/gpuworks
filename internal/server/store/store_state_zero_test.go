package store

import (
	"context"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// A Store built as a zero value has no shared state (storeState). The
// methods documented to answer on a store without a database node, a
// replicated writer or a database process answer that on it rather than
// dereference the missing state. #634 moved the store's fields into the
// shared state while #668 added the node's two fields with a nil check on
// the Store alone; merged, DatabaseHandoverNode panicked on &Store{}.
func TestAZeroStoreAnswersAsAStoreWithoutTheParts(t *testing.T) {
	s := &Store{}
	s.SetDatabaseNodeLeader(func() cluster.NodeLeader { return cluster.NodeLeader{} })
	if leader := s.DatabaseNodeLeader(); !leader.Known {
		t.Fatalf("DatabaseNodeLeader on a zero store = %+v, want a known leader", leader)
	}
	s.SetDatabaseLocalLeadership(func() cluster.LocalLeadership { return cluster.LocalLeadership{Known: true, Leading: true, LossSeq: 3} })
	if local := s.DatabaseLocalLeadership(); local != (cluster.LocalLeadership{}) {
		t.Fatalf("DatabaseLocalLeadership on a zero store = %+v, want zero", local)
	}
	if _, ok := s.DatabaseHandoverNode(); ok {
		t.Fatal("DatabaseHandoverNode on a zero store reported a node")
	}
	if _, err := s.PresentedDatabaseCertificate(context.Background()); err == nil {
		t.Fatal("PresentedDatabaseCertificate on a zero store observed a certificate")
	}
	s.OnWriterRefused(func() {})
	s.BoundForStop(time.Now(), time.Now())
	if backend := s.RuntimeBackend(); backend != (RuntimeBackend{}) {
		t.Fatalf("RuntimeBackend on a zero store = %+v, want the zero value (SQLite)", backend)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close on a zero store: %v", err)
	}
}
