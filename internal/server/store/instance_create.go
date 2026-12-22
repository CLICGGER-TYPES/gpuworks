package store

import (
	"context"

	"gpuworks.ai/gpuworks/internal/server/messages"

	"gorm.io/gorm"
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
	if err := s.commitPlacement(ctx, func(tx *gorm.DB) error {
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
		s.Bus.PublishChange("instance", inst.UUID, "created")
	}
	return nil
}
