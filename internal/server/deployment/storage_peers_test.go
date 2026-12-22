package deployment

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/version"
)

// A refresh writes this installation's heartbeat through the first
// connected writer that answers, and lists what that one read.
func TestStoragePeersRefresh(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*storageFake)
		want  []dto.StorageControlPlane
		calls []string
	}{
		{"first writer", func(f *storageFake) {
			f.replies["node-1"] = `{"peers":[{"id":"cp-2","name":"second","version":"v1","last_seen_seconds":7,"fresh":true},{"id":"cp-3","name":"third","last_seen_seconds":900}]}`
		}, []dto.StorageControlPlane{{ID: "cp-2", Name: "second", Version: "v1", LastSeenSeconds: 7, Fresh: true}, {ID: "cp-3", Name: "third", LastSeenSeconds: 900}},
			[]string{"writers", "node 1", "node 2", "identity", "call node-1"}},
		{"first writer offline", func(f *storageFake) { f.offline["node-1"] = true }, nil,
			[]string{"writers", "node 1", "node 2", "identity", "call node-2"}},
		{"first writer unreadable", func(f *storageFake) { f.errs["node 1"] = errLifecycleDisk }, nil,
			[]string{"writers", "node 1", "node 2", "identity", "call node-2"}},
		{"first writer fails", func(f *storageFake) { f.errs["call node-1"] = errLifecycleDisk }, nil,
			[]string{"writers", "node 1", "node 2", "identity", "call node-1", "call node-2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageFake()
			tc.edit(f)
			got, err := f.peers().Refresh(lifecycleRequest(t), &f.row)
			if err != nil || got == nil || !slices.Equal(got, tc.want) {
				t.Fatalf("peers = %+v, %v, want %+v", got, err, tc.want)
			}
			f.wantCalls(t, tc.calls...)
			want := proto.StoragePeersParams{StorageID: 5, ControlPlaneID: "cp-1", ControlPlaneName: "first", Version: version.Version, FreshSeconds: 300}
			for _, params := range f.params {
				if params != want {
					t.Fatalf("asked with %+v, want %+v", params, want)
				}
			}
		})
	}
}

// Only an identity that cannot be read or saved is the server's own
// failure, and then no node is asked; a reply that cannot be decoded ends
// the search.
func TestStoragePeersRefusals(t *testing.T) {
	read := []string{"writers", "node 1", "node 2"}
	asked := append(slices.Clone(read), "identity")
	for _, tc := range []struct {
		name  string
		edit  func(*storageFake)
		want  lifecycleRefusal
		calls []string
	}{
		{"writers unreadable", func(f *storageFake) { f.errs["writers"] = errLifecycleDisk }, lifecycleRefusal{KindConflict, "", errLifecycleDisk}, []string{"writers"}},
		{"no identity", func(f *storageFake) { f.errs["identity"] = errLifecycleDisk }, lifecycleRefusal{KindInternal, "", errLifecycleDisk}, asked},
		{"no writer", func(f *storageFake) { f.writable = nil }, lifecycleRefusal{KindConflict, messages.ErrorStorageNotWritable, nil}, []string{"writers", "identity"}},
		{"no writer answers", func(f *storageFake) {
			f.errs["call node-1"], f.errs["call node-2"] = errLifecycleDisk, errLifecycleDisk
		}, lifecycleRefusal{KindConflict, messages.ErrorStorageNotWritable, nil}, append(slices.Clone(asked), "call node-1", "call node-2")},
		{"bad reply", func(f *storageFake) { f.replies["node-1"] = `{"peers":` }, lifecycleRefusal{KindConflict, "", nil}, append(slices.Clone(asked), "call node-1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageFake()
			tc.edit(f)
			_, err := f.peers().Refresh(lifecycleRequest(t), &f.row)
			tc.want.check(t, err)
			f.wantCalls(t, tc.calls...)
		})
	}

	f := newStorageFake()
	_, err := NewStoragePeers(f, nil, nil).Refresh(lifecycleRequest(t), &f.row)
	lifecycleRefusal{KindConflict, messages.ErrorNodeRPCUnavailable, nil}.check(t, err)
	f.wantCalls(t, read...)
}

// A withdrawal names every writer that failed, where a refresh does not.
func TestStoragePeersWithdrawNamesTheFailures(t *testing.T) {
	f := newStorageFake()
	first, second := errors.New("first gone"), errors.New("second gone")
	f.errs["call node-1"], f.errs["call node-2"] = first, second
	writers := []uint{1, 2}
	err := f.peers().withdraw(lifecycleRequest(t), &f.row, storageFakeNodes(t, f, writers...))
	if !errors.Is(err, first) || !errors.Is(err, second) ||
		err.Error() != "remove storage heartbeat through node node-1: first gone\nremove storage heartbeat through node node-2: second gone" {
		t.Fatalf("withdraw = %v", err)
	}
	delete(f.errs, "call node-2")
	f.replies["node-2"] = `{"peers":`
	err = f.peers().withdraw(lifecycleRequest(t), &f.row, storageFakeNodes(t, f, writers...))
	if !errors.Is(err, first) || !strings.Contains(err.Error(), "\ndecode storage heartbeat removal from node node-2: ") {
		t.Fatalf("withdraw = %v", err)
	}
	for _, params := range f.params {
		if !params.Remove || params.StorageID != 5 || params.ControlPlaneID != "cp-1" {
			t.Fatalf("asked with %+v, want a removal", params)
		}
	}
}
