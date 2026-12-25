package store

import (
	"context"
	"path/filepath"

	"gpuworks.ai/gpuworks/internal/server/messages"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
)

// CreateInstances persists every rank of one replica generation in a single
// transaction, so a replica is written whole or not at all: a rank that fails
// to insert takes the ranks before it with it. reads[i], when given, are the
// model files insts[i] mounts. Each instance's created event is published only
// after the commit.
//
// Writing the rows is the placement, so it is a scheduling decision
// (commitSchedulingDecision): the scheduling generation this process holds is
// checked in the same transaction, before and after the rows, and a term that
// another member's term has superseded, or that recorded its own loss, commits
// nothing and gets ErrStaleSchedulingGeneration (ADR 0109 decision 2). Until
// the old controller stops, the member that leads now places the replica; a
// second write from the old term would be a second replica on the same cards.
// A commit that failed with its outcome unknown is ErrPlacementOutcomeUnknown
// (commitPlacement): the rows may stand, and the cards stay reserved for them.
func (s *Store) CreateInstances(ctx context.Context, insts []*Instance, reads [][]InstanceModelFile) error {
	return s.CreateInstancesWithWarnings(ctx, insts, reads, nil)
}

// CreateInstancesWithWarnings records the admission warning for each affected
// instance in the placement transaction. Reconciliation of a committed rank
// cannot repeat it and a rolled-back generation leaves no event behind.
func (s *Store) CreateInstancesWithWarnings(ctx context.Context, insts []*Instance, reads [][]InstanceModelFile, warnings map[string]messages.Warning) error {
	var created []InstanceEvent
	var releaseFiles []func()
	release := func() {
		for _, done := range releaseFiles {
			done()
		}
		releaseFiles = nil
	}
	defer release()
	if err := s.commitPlacement(ctx, func(tx *gorm.DB) error {
		release()
		var err error
		releaseFiles, err = s.pinInstanceModelFiles(tx, insts, reads)
		if err != nil {
			return err
		}
		created = created[:0]
		for i, inst := range insts {
			ev, err := s.createInstance(tx, inst)
			if err != nil {
				return err
			}
			created = append(created, ev)
			if warning, ok := warnings[inst.UUID]; ok {
				admission := InstanceEvent{InstanceID: inst.ID, InstanceUUID: inst.UUID, DeploymentID: inst.DeploymentID, NodeUUID: ev.NodeUUID}
				if err := addEventTo(tx, inst.TenantID, &admission, EventKindSchedule, warning.Code, warning.Params); err != nil {
					return err
				}
				created = append(created, admission)
			}
			if i >= len(reads) {
				continue
			}
			for _, read := range reads[i] {
				read.ID, read.InstanceID = 0, inst.ID
				if err := markTenant(tx, inst.TenantID).Create(&read).Error; err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, ev := range created {
		s.observe(ev, nil)
	}
	for _, inst := range insts {
		s.publishOwned(inst.TenantID, "instance", inst.UUID, "created")
	}
	return nil
}

// Pin the actual file rows until the same transaction commits the instance
// references. A placement computed before an eviction cannot outlive its row.
func (s *Store) pinInstanceModelFiles(tx *gorm.DB, insts []*Instance, reads [][]InstanceModelFile) ([]func(), error) {
	if len(reads) > len(insts) {
		return nil, ErrStateChanged
	}
	ids := make([]uint, 0)
	files := map[uint]*ModelFile{}
	for _, rank := range reads {
		for _, read := range rank {
			if _, seen := files[read.ModelFileID]; !seen {
				files[read.ModelFileID] = nil
				ids = append(ids, read.ModelFileID)
			}
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	var rows []ModelFile
	if err := tx.Select("id", "model_id", "storage_id", "node_id", "state", "path").Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) != len(ids) {
		return nil, ErrStateChanged
	}
	var releases []func()
	for i := range rows {
		file := &rows[i]
		release, err := s.modelFiles.acquire(modelFileRef(file), false)
		if err != nil {
			return releases, err
		}
		releases = append(releases, release)
		if file.State == proto.MFDeleting {
			return releases, ErrCacheDeletionPending
		}
		if !file.Ready() {
			return releases, ErrStateChanged
		}
		files[file.ID] = file
	}
	return releases, checkInstanceModelPaths(tx, insts, reads, files)
}

func checkInstanceModelPaths(tx *gorm.DB, insts []*Instance, reads [][]InstanceModelFile, files map[uint]*ModelFile) error {
	type mountKey struct{ storage, node uint }
	mounts := map[mountKey]string{}
	var sharedStorages, sharedNodes []uint
	for rank, refs := range reads {
		for _, read := range refs {
			file := files[read.ModelFileID]
			if file.NodeID == 0 {
				key := mountKey{file.StorageID, insts[rank].NodeID}
				if _, seen := mounts[key]; !seen {
					mounts[key] = ""
					sharedStorages = append(sharedStorages, key.storage)
					sharedNodes = append(sharedNodes, key.node)
				}
			}
		}
	}
	if len(mounts) > 0 {
		var states []StorageNodeState
		if err := tx.Select("node_id", "storage_id", "path").
			Where("storage_id IN ? AND node_id IN ? AND state = ?", sortedUnique(sharedStorages), sortedUnique(sharedNodes), proto.StorageStateReady).
			Find(&states).Error; err != nil {
			return err
		}
		for _, state := range states {
			mounts[mountKey{state.StorageID, state.NodeID}] = state.Path
		}
	}
	for rank, refs := range reads {
		for _, read := range refs {
			file := files[read.ModelFileID]
			nodeID := insts[rank].NodeID
			if file.ModelID != read.ModelID || (file.NodeID != 0 && file.NodeID != nodeID) {
				return ErrStateChanged
			}
			current := file.Path
			if file.NodeID == 0 {
				var ok bool
				current, ok = SharedHostPath(mounts[mountKey{file.StorageID, nodeID}], file.Path)
				if !ok {
					return ErrStateChanged
				}
			}
			if filepath.Clean(current) != filepath.Clean(read.HostPath) {
				return ErrStateChanged
			}
		}
	}
	return nil
}
