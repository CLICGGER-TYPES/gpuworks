package slurmcluster

import (
	"bytes"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster/slurmmodel"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var _ DeleteStore = (*store.SlurmClusterDeletion)(nil)

// deleteFake is an entryFake whose entry has nodes. A deletion that succeeds
// takes its row away.
type deleteFake struct {
	*entryFake
	blockers map[uint]slurmmodel.DeleteBlockers
	nodes    []slurmmodel.Node
	users    *slurmmodel.InUseError
	gone     bool
}

func newDeleteFake() *deleteFake {
	return &deleteFake{entryFake: newEntryFake(), nodes: []slurmmodel.Node{{ID: 1, UUID: "a"}, {ID: 2, UUID: "b"}}}
}

func (f *deleteFake) SlurmClusterDeleteBlockers(ids ...uint) (map[uint]slurmmodel.DeleteBlockers, error) {
	return f.blockers, f.call(fmt.Sprint("blockers ", ids))
}

func (f *deleteFake) SlurmClusterNodes(id uint) ([]slurmmodel.Node, error) {
	if err := f.call(fmt.Sprint("nodes ", id)); err != nil {
		return nil, err
	}
	return slices.Clone(f.nodes), nil
}

func (f *deleteFake) SlurmNodeUsers(ids ...uint) (*slurmmodel.InUseError, error) {
	if err := f.call(fmt.Sprint("users ", ids)); err != nil {
		return nil, err
	}
	return f.users, nil
}

func (f *deleteFake) RevokeSlurmCluster(uuid string) error { return f.call("revoke " + uuid) }

func (f *deleteFake) DeleteSlurmNode(uuid string) error {
	if err := f.call("delete node " + uuid); err != nil {
		return err
	}
	f.nodes = slices.DeleteFunc(f.nodes, func(n slurmmodel.Node) bool { return n.UUID == uuid })
	return nil
}

func (f *deleteFake) DeleteSlurmCluster(uuid string) error {
	if err := f.call("delete " + uuid); err != nil {
		return err
	}
	f.gone = true
	return nil
}

// The calls of a deletion with the nodes, in order.
var deleteCalls = []string{
	"by uuid", "blockers [7]", "nodes 7", "users [1 2]",
	"revoke entry-7", "delete node a", "delete node b", "delete entry-7",
}

// rememberingEntry is a memory that holds something of the fake's entry.
func rememberingEntry(t *testing.T) *Memory {
	t.Helper()
	m := New()
	if _, err := m.IssueSetupCode(fakeEntryID); err != nil {
		t.Fatal(err)
	}
	return m
}

// wantKept checks that a deletion that failed forgot nothing.
func wantKept(t *testing.T, m *Memory, f *deleteFake) {
	t.Helper()
	if f.gone || !m.holds(fakeEntryID) {
		t.Fatalf("a failed deletion: entry gone %v, remembered %v", f.gone, m.holds(fakeEntryID))
	}
}

func TestDeleteEntryAlone(t *testing.T) {
	// What would keep the nodes is not asked about without them.
	f, m := newDeleteFake(), rememberingEntry(t)
	f.blockers = map[uint]slurmmodel.DeleteBlockers{fakeEntryID: {Online: 1}}
	var log bytes.Buffer
	if err := m.DeleteEntry(f, slog.New(slog.NewTextHandler(&log, nil)), fakeEntryUUID, false); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, "by uuid", "delete entry-7")
	if !f.gone || m.holds(fakeEntryID) || log.Len() != 0 {
		t.Fatalf("entry gone %v, remembered %v, logged %q", f.gone, m.holds(fakeEntryID), log.String())
	}
}

// The entry is revoked before a node goes, and goes itself last.
func TestDeleteEntryWithItsNodes(t *testing.T) {
	f, m := newDeleteFake(), rememberingEntry(t)
	// Deployments alone among the blockers do not refuse: the nodes' users
	// are asked for by name.
	f.blockers = map[uint]slurmmodel.DeleteBlockers{fakeEntryID: {Deployments: 1}, 8: {Online: 1, Instances: 1}}
	var log bytes.Buffer
	if err := m.DeleteEntry(f, slog.New(slog.NewTextHandler(&log, nil)), fakeEntryUUID, true); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, deleteCalls...)
	if !f.gone || len(f.nodes) != 0 || m.holds(fakeEntryID) {
		t.Fatalf("entry gone %v, nodes %v, remembered %v", f.gone, f.nodes, m.holds(fakeEntryID))
	}
	if !strings.Contains(log.String(), `msg="slurm cluster nodes deleted with their entry" cluster=hpc nodes=2`) {
		t.Fatalf("logged %q", log.String())
	}
}

func TestDeleteEntryWithItsNodesWhenItHasNone(t *testing.T) {
	f := newDeleteFake()
	f.nodes = nil
	if err := New().DeleteEntry(f, nil, fakeEntryUUID, true); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, "by uuid", "blockers [7]", "nodes 7", "users []", "revoke entry-7", "delete entry-7")
}

// Each refusal of the nodes, with the later ones true too. None writes.
func TestDeleteEntryRefusesNodesThatCannotGo(t *testing.T) {
	users := &slurmmodel.InUseError{Code: messages.ErrorSlurmClusterNodesInUse, Text: "deployments name nodes", Params: map[string]any{"deployment_count": 2}}
	for _, tc := range []struct {
		name       string
		blockers   slurmmodel.DeleteBlockers
		code, text string
		params     map[string]any
		calls      int
	}{
		{"online", slurmmodel.DeleteBlockers{Online: 3, Instances: 2, Deployments: 1}, messages.ErrorSlurmClusterNodesOnline,
			"agents of the cluster are still connected: uninstall them first", map[string]any{"count": 3}, 2},
		{"instances", slurmmodel.DeleteBlockers{Instances: 2, Deployments: 1}, messages.ErrorSlurmClusterNodesHaveInstances,
			"some nodes of the cluster have instances: stop their deployments first", map[string]any{"count": 2}, 2},
		{"deployments", slurmmodel.DeleteBlockers{}, users.Code, users.Text, users.Params, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, m := newDeleteFake(), rememberingEntry(t)
			f.blockers, f.users = map[uint]slurmmodel.DeleteBlockers{fakeEntryID: tc.blockers}, users
			err := m.DeleteEntry(f, nil, fakeEntryUUID, true)
			wantRefusal(t, err, KindConflict, tc.code, tc.text, tc.params)
			f.wantCalls(t, deleteCalls[:tc.calls]...)
			wantKept(t, m, f)
		})
	}
}

// A failure of each call ends the deletion there: before the revocation
// nothing is written, after it the nodes not yet deleted stay.
func TestDeleteEntryStopsAtTheCallThatFails(t *testing.T) {
	for i, call := range deleteCalls {
		t.Run(call, func(t *testing.T) {
			f, m := newDeleteFake(), rememberingEntry(t)
			f.fail[call] = errDisk
			kind := KindInternal
			if strings.HasPrefix(call, "delete node ") {
				// Any failure to delete a node is a conflict.
				kind = KindConflict
			}
			wantFailure(t, m.DeleteEntry(f, nil, fakeEntryUUID, true), kind, errDisk)
			f.wantCalls(t, deleteCalls[:i+1]...)
			wantKept(t, m, f)
		})
	}
}

// The nodes are logged as deleted even when the entry then stays.
func TestDeleteEntryLogsTheNodesBeforeTheEntryGoes(t *testing.T) {
	for call, logged := range map[string]bool{"delete node b": false, "delete entry-7": true} {
		f := newDeleteFake()
		f.fail[call] = errDisk
		var log bytes.Buffer
		if err := New().DeleteEntry(f, slog.New(slog.NewTextHandler(&log, nil)), fakeEntryUUID, true); err == nil {
			t.Fatalf("%s: no error", call)
		}
		if got := log.Len() != 0; got != logged {
			t.Fatalf("%s failed: logged %q", call, log.String())
		}
	}
}

// An entry gone before the deletion, or deleted by another request on the
// way, is not found; a node gone meanwhile is as good as deleted.
func TestDeleteEntryOfWhatIsGone(t *testing.T) {
	f := newDeleteFake()
	wantFailure(t, New().DeleteEntry(f, nil, "missing", true), KindNotFound, slurmmodel.ErrNotFound)
	f.wantCalls(t, "by uuid")
	for _, tc := range []struct {
		call  string
		calls int
	}{{"revoke entry-7", 5}, {"delete entry-7", 8}} {
		f, m := newDeleteFake(), rememberingEntry(t)
		f.fail[tc.call] = slurmmodel.ErrNotFound
		wantFailure(t, m.DeleteEntry(f, nil, fakeEntryUUID, true), KindNotFound, slurmmodel.ErrNotFound)
		f.wantCalls(t, deleteCalls[:tc.calls]...)
		wantKept(t, m, f)
	}
	f = newDeleteFake()
	f.fail["delete node a"] = slurmmodel.ErrNotFound
	if err := New().DeleteEntry(f, nil, fakeEntryUUID, true); err != nil {
		t.Fatal(err)
	}
	f.wantCalls(t, deleteCalls...)
}

// The store's own refusals: an entry that still has nodes, and a node a
// deployment came to use after the check.
func TestDeleteEntryRefusedByTheStore(t *testing.T) {
	hasNodes := &slurmmodel.InUseError{Code: messages.ErrorSlurmClusterHasNodes, Text: "remove the cluster's nodes first", Params: map[string]any{"node_count": 2}}
	f, m := newDeleteFake(), rememberingEntry(t)
	f.fail["delete entry-7"] = hasNodes
	wantRefusal(t, m.DeleteEntry(f, nil, fakeEntryUUID, false), KindConflict, hasNodes.Code, hasNodes.Text, hasNodes.Params)
	f.wantCalls(t, "by uuid", "delete entry-7")
	wantKept(t, m, f)

	nodeInUse := &slurmmodel.InUseError{Code: messages.ErrorNodeInUse, Text: "deployments use this node", Params: map[string]any{"deployment_count": 1}}
	f, m = newDeleteFake(), rememberingEntry(t)
	f.fail["delete node b"] = nodeInUse
	wantRefusal(t, m.DeleteEntry(f, nil, fakeEntryUUID, true), KindConflict, nodeInUse.Code, nodeInUse.Text, nodeInUse.Params)
	f.wantCalls(t, deleteCalls[:7]...)
	wantKept(t, m, f)
	if len(f.nodes) != 1 || f.nodes[0].UUID != "b" {
		t.Fatalf("nodes left = %v, want b", f.nodes)
	}
}
