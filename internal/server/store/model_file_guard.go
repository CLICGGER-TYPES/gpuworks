package store

import "sync"

// Reservations protect the interval between inspecting a model file and
// writing instance references or finishing remote deletion in this process.
// In a cluster, management writes normally run on the leader. A new leader
// does not inherit reservations, and writes applied by other members cannot
// see them. Before deletion records MFDeleting, the reservation provides no
// cross-member exclusion. The persisted intent and operation ID govern
// recovery once that state is committed.
type modelFileGuard struct {
	mu     sync.Mutex
	active map[FileRef]*modelFileReservations // keyed by model and storage
}

type modelFileReservations struct {
	whole bool
	nodes map[uint]int // -1 for node deletion, positive for readers or mutations
}

func (g *modelFileGuard) acquire(ref FileRef, deleting bool) (func(), error) {
	key := FileRef{ModelID: ref.ModelID, StorageID: ref.StorageID}
	whole := deleting && ref.NodeID == 0
	g.mu.Lock()
	defer g.mu.Unlock()
	group := g.active[key]
	if group != nil && (group.whole || (whole && len(group.nodes) != 0) ||
		group.nodes[ref.NodeID] < 0 || (deleting && group.nodes[ref.NodeID] != 0)) {
		return nil, ErrCacheDeletionPending
	}
	if group == nil {
		group = &modelFileReservations{nodes: make(map[uint]int)}
		if g.active == nil {
			g.active = make(map[FileRef]*modelFileReservations)
		}
		g.active[key] = group
	}
	switch {
	case whole:
		group.whole = true
	case deleting:
		group.nodes[ref.NodeID] = -1
	default:
		group.nodes[ref.NodeID]++
	}
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if whole {
			group.whole = false
		} else if group.nodes[ref.NodeID] <= 1 {
			delete(group.nodes, ref.NodeID)
		} else {
			group.nodes[ref.NodeID]--
		}
		if len(group.nodes) == 0 && !group.whole {
			delete(g.active, key)
		}
	}, nil
}

func (g *modelFileGuard) deleting(ref FileRef) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	group := g.active[FileRef{ModelID: ref.ModelID, StorageID: ref.StorageID}]
	return group != nil && (group.whole || group.nodes[ref.NodeID] < 0)
}

// deletingModels identifies registrations that must retain their owner until
// the remote deletion completes. A catalogue-only deletion must not drop them.
func (g *modelFileGuard) deletingModels(storageID uint) map[uint]bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := map[uint]bool{}
	for key, group := range g.active {
		if storageID != 0 && key.StorageID != storageID {
			continue
		}
		if group.whole {
			out[key.ModelID] = true
			continue
		}
		for _, count := range group.nodes {
			if count < 0 {
				out[key.ModelID] = true
				break
			}
		}
	}
	return out
}

// ReserveModelFileDeletion covers a single node copy, or the shared copy and
// all its caches when NodeID is zero.
func (s *Store) ReserveModelFileDeletion(ref FileRef) (func(), error) {
	return s.modelFiles.acquire(s.resolveRef(ref), true)
}

func modelFileRef(file *ModelFile) FileRef {
	return FileRef{ModelID: file.ModelID, StorageID: file.StorageID, NodeID: file.NodeID}
}
